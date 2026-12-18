// Package sources 实现模型源适配器（PRD F-C07 对接开源模型仓库）。
//
// 支持：
//   - hf://<org>/<repo>[@revision][/file]      HuggingFace Hub（默认 hf-mirror 内网镜像可覆盖端点）
//   - ms://<org>/<model>[@revision][/file]     ModelScope（国内仓，昇腾/内网常用）
//   - s3://<bucket>/<key>                      S3/MinIO（AWS SigV4，支持自签端点）
//
// 统一契约：Fetch(source, destDir, opts) 返回 (sizeBytes, sha256, files, err)。
// 下载走「清单 → 逐文件并发下载 → sha256 聚合」，断点由调用方以目录存在性判断（重导=清目录重拉）。
// 安全：hf/ms 下载 URL 只允许 http(s)；token 经环境变量或 Opts 注入，不落盘不落日志。
package sources

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Options 源适配器选项。
type Options struct {
	HTTPClient  *http.Client // nil = 默认（10min 超时，适配大文件）
	HFEndpoint  string       // HF API/CDN 基址（默认 https://huggingface.co；内网镜像 https://hf-mirror.com）
	MSEndpoint  string       // ModelScope 基址（默认 https://modelscope.cn）
	HFToken     string       // HF token（gated 仓库）
	MSToken     string       // ModelScope token（私有仓）
	Concurrency int          // 并发下载数（默认 4）
	MinPartSize int64        // sha256 流式块（默认 1MiB）
	NowFn       func() time.Time
}

func (o *Options) defaults() {
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{Timeout: 10 * time.Minute}
	}
	if o.HFEndpoint == "" {
		o.HFEndpoint = "https://huggingface.co"
	}
	if o.MSEndpoint == "" {
		o.MSEndpoint = "https://modelscope.cn"
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 4
	}
	if o.MinPartSize <= 0 {
		o.MinPartSize = 1 << 20
	}
	if o.NowFn == nil {
		o.NowFn = time.Now
	}
}

// Result 一次拉取的结果。
type Result struct {
	SizeBytes int64
	Sha256    string // 全部文件按相对路径排序后聚合的清单哈希；单文件=文件哈希
	Files     []FileRecord
}

// FileRecord 单文件记录。
type FileRecord struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	Sha256  string `json:"sha256"`
}

// Parse 解析 source URI：scheme://repo[@revision][/path]。
// hf/ms 仓库标识是两段（org/model），s3 是 bucket[/key]，file 是路径。
func Parse(source string) (scheme, repo, revision, subpath string, err error) {
	i := strings.Index(source, "://")
	if i < 0 {
		return "", "", "", "", fmt.Errorf("源必须带 scheme（hf:// ms:// s3:// file://），收到 %q", source)
	}
	scheme = source[:i]
	rest := source[i+3:]
	if j := strings.IndexAny(rest, "?#"); j >= 0 {
		rest = rest[:j]
	}
	segs := strings.Split(rest, "/")
	// 每个的 repo 段数：hf/ms=2（org/model），其余=1
	repoSegs := 2
	if scheme == "hf" || scheme == "ms" {
		repoSegs = 2
	} else {
		repoSegs = 1
	}
	if scheme == "file" {
		// file:///abs/path → segs = ["", "abs", "path"]；repo = 完整路径（空首段还原）
		if len(segs) < 3 {
			return "", "", "", "", fmt.Errorf("file:// 须为绝对路径: %q", source)
		}
		return scheme, "/" + strings.Join(segs[1:], "/"), "", "", nil
	}
	if len(segs) < repoSegs || segs[0] == "" {
		return "", "", "", "", fmt.Errorf("源缺少仓库标识: %q", source)
	}
	repo = strings.Join(segs[:repoSegs], "/")
	subpath = strings.Trim(strings.Join(segs[repoSegs:], "/"), "/")
	revision = ""
	if at := strings.LastIndex(repo, "@"); at > 0 {
		revision = repo[at+1:]
		repo = repo[:at]
	}
	if repo == "" {
		return "", "", "", "", fmt.Errorf("源缺少仓库标识: %q", source)
	}
	return scheme, repo, revision, subpath, nil
}

// Fetch 按 scheme 分发。
func Fetch(source, destDir string, opts Options) (*Result, error) {
	opts.defaults()
	scheme, repo, revision, subpath, err := Parse(source)
	if err != nil {
		return nil, err
	}
	switch scheme {
	case "hf":
		return fetchHF(repo, revision, subpath, destDir, opts)
	case "ms":
		return fetchMS(repo, revision, subpath, destDir, opts)
	case "s3":
		return fetchS3(repo, revision, subpath, destDir, opts)
	default:
		return nil, fmt.Errorf("未知源 scheme %q（支持 hf:// ms:// s3:// file://）", scheme)
	}
}

// ---------- HuggingFace ----------

// hfListEntry HF tree API 返回项。
type hfListEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Size int64  `json:"size"`
	LFS  *struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"lfs"`
}

func fetchHF(repo, revision, subpath, destDir string, opts Options) (*Result, error) {
	if revision == "" {
		revision = "main"
	}
	api := fmt.Sprintf("%s/api/models/%s/tree/%s", strings.TrimSuffix(opts.HFEndpoint, "/"), repo, revision)
	if subpath != "" {
		api += "/" + subpath
	}
	var entries []hfListEntry
	if err := getJSON(opts.HTTPClient, api, opts.HFToken, &entries); err != nil {
		return nil, fmt.Errorf("HF 清单获取失败（检查仓库与镜像可达性）: %w", err)
	}
	var files []fileTask
	var walk func(list []hfListEntry) error
	walk = func(list []hfListEntry) error {
		for _, e := range list {
			switch e.Type {
			case "directory":
				sub := strings.TrimPrefix(e.Path, subpath+"/")
				childAPI := fmt.Sprintf("%s/api/models/%s/tree/%s/%s", strings.TrimSuffix(opts.HFEndpoint, "/"), repo, revision, e.Path)
				var children []hfListEntry
				if err := getJSON(opts.HTTPClient, childAPI, opts.HFToken, &children); err != nil {
					return fmt.Errorf("HF 子目录 %s 获取失败: %w", e.Path, err)
				}
				if err := walk(children); err != nil {
					return err
				}
				_ = sub
			case "file":
				rel := e.Path
				if subpath != "" {
					rel = strings.TrimPrefix(e.Path, subpath+"/")
				}
				files = append(files, fileTask{
					relPath: rel,
					size:    e.Size,
					download: func() (string, error) {
						// resolve 端点跟随重定向到 CDN（hf-mirror 同路径结构）
						u := fmt.Sprintf("%s/%s/resolve/%s/%s",
							strings.TrimSuffix(opts.HFEndpoint, "/"), repo, revision, e.Path)
						return downloadFile(opts.HTTPClient, u, opts.HFToken,
							filepath.Join(destDir, rel))
					},
				})
			}
		}
		return nil
	}
	if err := walk(entries); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("HF 仓库 %s@%s 未找到文件（检查 revision 与子路径）", repo, revision)
	}
	return runDownloads(files, destDir, opts)
}

// ---------- ModelScope ----------

// msListEntry ModelScope repo files API 返回项。
type msListEntry struct {
	Path string `json:"Path"`
	Type string `json:"Type"`
	Size int64  `json:"Size"`
}

func fetchMS(repo, revision, subpath, destDir string, opts Options) (*Result, error) {
	if revision == "" {
		revision = "master"
	}
	var org, name string
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("ms:// 源须为 org/model 形式: %q", repo)
	}
	org, name = parts[0], parts[1]
	api := fmt.Sprintf("%s/api/v1/models/%s/%s/repo/files?Revision=%s&Recursive=true",
		strings.TrimSuffix(opts.MSEndpoint, "/"), org, name, url.QueryEscape(revision))
	var resp struct {
		Data struct {
			Files []msListEntry `json:"Files"`
		} `json:"Data"`
	}
	if err := getJSON(opts.HTTPClient, api, opts.MSToken, &resp); err != nil {
		return nil, fmt.Errorf("ModelScope 清单获取失败: %w", err)
	}
	var files []fileTask
	for _, e := range resp.Data.Files {
		if e.Type != "blob" {
			continue
		}
		if subpath != "" && e.Path != subpath && !strings.HasPrefix(e.Path, subpath+"/") {
			continue // 精确单文件或目录前缀
		}
		rel := e.Path
		if subpath != "" {
			rel = strings.TrimPrefix(e.Path, subpath+"/")
		}
		files = append(files, fileTask{
			relPath: rel,
			size:    e.Size,
			download: func() (string, error) {
				// 官方 raw 端点：api/v1/models/{org}/{name}/repo?Revision&FilePath（二进制流）
				u := fmt.Sprintf("%s/api/v1/models/%s/%s/repo?Revision=%s&FilePath=%s",
					strings.TrimSuffix(opts.MSEndpoint, "/"), org, name,
					url.QueryEscape(revision), url.QueryEscape(e.Path))
				return downloadFile(opts.HTTPClient, u, opts.MSToken, filepath.Join(destDir, rel))
			},
		})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("ModelScope 仓库 %s@%s 未找到文件", repo, revision)
	}
	return runDownloads(files, destDir, opts)
}

// ---------- S3 / MinIO（AWS SigV4 精简实现） ----------

func fetchS3(spec, revision, subpath, destDir string, opts Options) (*Result, error) {
	// spec = bucket[/prefix]；revision 携带 region（默认 us-east-1）；endpoint 由环境注入
	endpoint := os.Getenv("AWS_S3_ENDPOINT") // 如 http://minio.internal:9000
	if endpoint == "" {
		endpoint = "https://s3." + orStr(revision, "us-east-1") + ".amazonaws.com"
	}
	region := orStr(revision, "us-east-1")
	ak := os.Getenv("AWS_ACCESS_KEY_ID")
	sk := os.Getenv("AWS_SECRET_ACCESS_KEY")
	bucket := spec
	prefix := subpath
	if subpath == "" {
		// bucket/key 形式：key 作为 prefix 列出
		if i := strings.Index(spec, "/"); i > 0 {
			bucket, prefix = spec[:i], spec[i+1:]
		}
	}
	_ = prefix

	signer := &sigV4{ak: ak, sk: sk, region: region, service: "s3"}

	// ListObjectsV2（XML 极简解析：取 <Key>）
	listURL := fmt.Sprintf("%s/%s?list-type=2&max-keys=1000", strings.TrimSuffix(endpoint, "/"), bucket)
	body, code, err := signer.do(opts.HTTPClient, "GET", listURL, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("S3 列举失败: %w", err)
	}
	if code != 200 {
		return nil, fmt.Errorf("S3 列举失败: HTTP %d（检查凭证/端点）", code)
	}
	keys := extractXMLKeys(string(body))
	if len(keys) == 0 {
		return nil, fmt.Errorf("S3 bucket %s 无对象（检查 prefix）", bucket)
	}
	var files []fileTask
	for _, k := range keys {
		if prefix != "" && !strings.HasPrefix(k, prefix+"/") {
			continue
		}
		rel := k
		if prefix != "" {
			rel = strings.TrimPrefix(k, prefix+"/")
		}
		if rel == "" {
			continue
		}
		objURL := fmt.Sprintf("%s/%s/%s", strings.TrimSuffix(endpoint, "/"), bucket, k)
		files = append(files, fileTask{
			relPath: rel,
			download: func() (string, error) {
				b, c, e := signer.do(opts.HTTPClient, "GET", objURL, nil, nil)
				if e != nil {
					return "", e
				}
				if c != 200 {
					return "", fmt.Errorf("S3 对象 %s 下载失败: HTTP %d", k, c)
				}
				dst := filepath.Join(destDir, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					return "", err
				}
				if err := os.WriteFile(dst, b, 0644); err != nil {
					return "", err
				}
				return dst, nil
			},
		})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("S3 bucket %s prefix %q 下无对象", bucket, prefix)
	}
	return runDownloads(files, destDir, opts)
}

func extractXMLKeys(xml string) []string {
	var keys []string
	for {
		i := strings.Index(xml, "<Key>")
		if i < 0 {
			break
		}
		j := strings.Index(xml[i:], "</Key>")
		if j < 0 {
			break
		}
		keys = append(keys, xml[i+5:i+j])
		xml = xml[i+j:]
	}
	return keys
}

func orStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ---------- 公共下载管线 ----------

type fileTask struct {
	relPath  string
	size     int64
	download func() (string, error) // 返回落盘路径
}

func runDownloads(files []fileTask, destDir string, opts Options) (*Result, error) {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var records []FileRecord
	errs := make([]error, len(files))
	sem := make(chan struct{}, opts.Concurrency)
	var wg sync.WaitGroup
	for i, f := range files {
		wg.Add(1)
		go func(i int, f fileTask) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			dst, err := f.download()
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", f.relPath, err)
				return
			}
			sha, size, err := fileSha256(dst)
			if err != nil {
				errs[i] = fmt.Errorf("%s: 校验失败: %w", f.relPath, err)
				return
			}
			mu.Lock()
			records = append(records, FileRecord{RelPath: filepath.ToSlash(f.relPath), Size: size, Sha256: sha})
			mu.Unlock()
		}(i, f)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].RelPath < records[j].RelPath })
	var total int64
	h := sha256.New()
	for _, r := range records {
		total += r.Size
		fmt.Fprintf(h, "%s:%d:%s\n", r.RelPath, r.Size, r.Sha256)
	}
	return &Result{SizeBytes: total, Sha256: hex.EncodeToString(h.Sum(nil)), Files: records}, nil
}

func getJSON(c *http.Client, u, token string, out any) error {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("User-Agent", "pime-modelctl/0.1")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func downloadFile(c *http.Client, u, token, dst string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("User-Agent", "pime-modelctl/0.1")
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return "", err
	}
	out, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer func() { _ = out.Close() }()
	if _, err := io.Copy(out, resp.Body); err != nil {
		return "", err
	}
	return dst, nil
}

func fileSha256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

var _ = path.Join
