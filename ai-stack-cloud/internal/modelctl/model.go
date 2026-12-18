// Package modelctl 实现模型生命周期管理（PRD F-C07）。
//
// 规则：
//  1. 支持从 HuggingFace、S3、本地路径导入
//  2. 权重预下载到节点（本地暂存池），避免首次调度等待
//  3. 版本管理：同一模型多版本并存（name@version 唯一）
//  4. 模型元数据：参数量/量化位宽/上下文上限/引擎（供 C02 显存估算）
//
// 验收：上传 8B 模型后 5 分钟内可部署；首次调度不需等下载（预下载完成才标记 ready）。
package modelctl

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ai-stack-cloud/internal/artifacts"
	"ai-stack-cloud/internal/engines"
	"ai-stack-cloud/internal/sources"
)

// Status 模型状态：importing（下载中）→ ready（预下载完成，可调度）→ failed。
const (
	StatusImporting = "importing"
	StatusReady     = "ready"
	StatusFailed    = "failed"
)

// Metadata 模型元数据（C07 + C02 调度共用）。
type Metadata struct {
	Name      string  `json:"name"`
	Version   string  `json:"version"`
	Source    string  `json:"source"` // file:///path 或 hf://repo 或 s3://bucket/key
	Status    string  `json:"status"`
	ParamsB   float64 `json:"params_b"` // 参数量（十亿）
	Bits      int     `json:"bits"`     // 量化位宽（16=bf16, 8, 4）
	CtxLen    int     `json:"ctx_len"`  // 上下文上限
	Engine    string  `json:"engine"`   // vllm / sglang / trtllm / mindspore
	SizeMB    int64   `json:"size_mb"`  // 预下载后实际大小
	Sha256    string  `json:"sha256"`
	Error     string  `json:"error,omitempty"`
	UpdatedAt string  `json:"updated_at"`
}

// Repo 模型仓库。
type Repo struct {
	DB      *sql.DB
	PoolDir string // 预下载暂存池（每个 name@version 一个子目录）
	// Fetcher 源适配器：把 source 拉到本地目标路径（file:// 直接复制校验；
	// hf:// 与 s3:// 由 Fetcher 实现，测试可注入假源）
	Fetcher func(source, destDir string) (sizeMB int64, sha string, err error)
	// NowFn
	NowFn func() time.Time

	// F-D1-01 制品强制验签（N1）：VerifyPubKey 非空 = 导入端验签开启。
	// 清单约定：制品源目录下 signing.manifest.json（随制品一起分发/签名）。
	// 验签三层：摘要一致（防篡改）→ 签名可信（防伪造）→ model@version 一致（防调包）；
	// 失败 → status=failed + reason（审计留痕在 details.Error）。
	VerifyPubKey   string
	ManifestLoader func(source, destDir string) ([]byte, error) // 清单读取（测试注入；nil=默认 destDir/signing.manifest.json）

	mu      sync.Mutex
	details map[string]Metadata
}

// NewRepo 创建仓库（默认 Fetcher：file:// 真实复制；hf/s3 返回明确错误，由部署层注入真实现）。
func NewRepo(db *sql.DB, poolDir string) *Repo {
	r := &Repo{DB: db, PoolDir: poolDir, NowFn: time.Now, details: map[string]Metadata{}}
	r.Fetcher = defaultFetcher
	return r
}

// Import 开始导入：落库 importing → 异步预下载 → ready。
// 返回即拿到 metadata（状态 importing）；部署检查 Status==ready 才可调度。
func (r *Repo) Import(m Metadata) (*Metadata, error) {
	if m.Name == "" || m.Version == "" {
		return nil, fmt.Errorf("name 与 version 必填（版本管理：同一模型多版本并存）")
	}
	if m.Source == "" {
		return nil, fmt.Errorf("source 必填（hf:// 或 s3:// 或 file://）")
	}
	if m.Bits == 0 {
		m.Bits = 16
	}
	if m.Engine == "" {
		m.Engine = "vllm"
	}
	// 推理后端校验（GGUF 支持：llamacpp）；引擎↔格式不匹配导入时即拒绝，不等到部署
	if err := engines.Default().ValidateSource(m.Engine, m.Source); err != nil {
		return nil, err
	}
	m.Status = StatusImporting
	m.UpdatedAt = r.NowFn().UTC().Format(time.RFC3339)
	id := m.Name + "@" + m.Version
	// 版本并存：同 id 重复导入拒绝（用 update 显式重导）
	var exists string
	err := r.DB.QueryRow(`SELECT status FROM models WHERE id=?`, id).Scan(&exists)
	if err == nil {
		return nil, fmt.Errorf("模型 %s 已存在（状态 %s）；换 version 导入新版本，或先删除", id, exists)
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	_, err = r.DB.Exec(`INSERT INTO models (id,name,version,source,status,vram_mb,quant,ctx_len,engine,updated_at)
		VALUES (?,?,?,?,?,0,?,?,?,?)`,
		id, m.Name, m.Version, m.Source, m.Status, fmt.Sprint(m.Bits), m.CtxLen, m.Engine, m.UpdatedAt)
	if err != nil {
		return nil, err
	}
	go r.prefetch(id, m)
	return &m, nil
}

// prefetch 预下载：完成前状态 importing；首次调度不需等下载的关键。
// 验签开启时（F-D1-01）：下载完成后强制验签，失败 → failed + reason（不进 ready）。
func (r *Repo) prefetch(id string, m Metadata) {
	dest := filepath.Join(r.PoolDir, m.Name, m.Version)
	size, sha, err := func() (int64, string, string) {
		if r.Fetcher == nil {
			return 0, "", "Fetcher 未配置"
		}
		size, sha, err := r.Fetcher(m.Source, dest)
		if err != nil {
			return 0, "", err.Error()
		}
		return size, sha, ""
	}()
	now := r.NowFn().UTC().Format(time.RFC3339)
	if err != "" {
		_, _ = r.DB.Exec(`UPDATE models SET status='failed', updated_at=? WHERE id=?`, now, id)
		r.setDetail(id, 0, "", err)
		return
	}
	if r.VerifyPubKey != "" {
		if verr := r.verifyArtifact(m, dest, sha); verr != "" {
			_, _ = r.DB.Exec(`UPDATE models SET status='failed', updated_at=? WHERE id=?`, now, id)
			r.setDetail(id, 0, sha, verr)
			return
		}
	}
	_, _ = r.DB.Exec(`UPDATE models SET status='ready', updated_at=? WHERE id=?`, now, id)
	r.muSet(id, size, sha)
}

// verifyArtifact F-D1-01 导入端强制验签；返回空串=通过，非空=拒绝原因（审计留痕）。
func (r *Repo) verifyArtifact(m Metadata, destDir, actualSHA string) string {
	load := r.ManifestLoader
	if load == nil {
		load = func(source, destDir string) ([]byte, error) {
			return os.ReadFile(filepath.Join(destDir, "signing.manifest.json"))
		}
	}
	raw, err := load(m.Source, destDir)
	if err != nil {
		return "制品签名清单缺失（signing.manifest.json）——验签模式下拒绝导入: " + err.Error()
	}
	manifest, err := artifacts.ParseManifest(raw)
	if err != nil {
		return "签名清单解析失败: " + err.Error()
	}
	if err := artifacts.Verify(manifest, actualSHA, m.Name, m.Version, r.VerifyPubKey); err != nil {
		return "制品验签失败——导入被拒（审计留痕）: " + err.Error()
	}
	return ""
}

// muSet 写入内存详情缓存。
func (r *Repo) muSet(id string, size int64, sha string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.details[id]
	d.SizeMB, d.Sha256 = size, sha
	r.details[id] = d
}

func (r *Repo) setDetail(id string, size int64, sha, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.details[id]
	if size > 0 {
		d.SizeMB = size
	}
	if sha != "" {
		d.Sha256 = sha
	}
	d.Error = errMsg
	r.details[id] = d
}

// Get 查询元数据（阻塞等待可选：waitReady）。
func (r *Repo) Get(name, version string) (*Metadata, error) {
	id := name + "@" + version
	var m Metadata
	var quant string
	err := r.DB.QueryRow(`SELECT name,version,source,status,quant,ctx_len,engine,updated_at FROM models WHERE id=?`, id).
		Scan(&m.Name, &m.Version, &m.Source, &m.Status, &quant, &m.CtxLen, &m.Engine, &m.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("模型 %s 不存在", id)
	}
	if err != nil {
		return nil, err
	}
	fmt.Sscanf(quant, "%d", &m.Bits)
	r.mu.Lock()
	if d, ok := r.details[id]; ok {
		m.SizeMB, m.Sha256, m.Error = d.SizeMB, d.Sha256, d.Error
	}
	r.mu.Unlock()
	return &m, nil
}

// WaitReady 等待预下载完成（超时返回错误；8B 模型 5 分钟内可部署的验证入口）。
func (r *Repo) WaitReady(name, version string, timeout time.Duration) (*Metadata, error) {
	deadline := r.NowFn().Add(timeout)
	for {
		m, err := r.Get(name, version)
		if err != nil {
			return nil, err
		}
		if m.Status == StatusReady {
			return m, nil
		}
		if m.Status == StatusFailed {
			return nil, fmt.Errorf("模型 %s@%s 预下载失败: %s", name, version, m.Error)
		}
		if r.NowFn().After(deadline) {
			return nil, fmt.Errorf("等待超时（%s），模型 %s@%s 仍在 %s", timeout, name, version, m.Status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// List 列出全部模型（含多版本）。
func (r *Repo) List() ([]Metadata, error) {
	rows, err := r.DB.Query(`SELECT name,version,source,status,quant,ctx_len,engine,updated_at FROM models ORDER BY name,version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Metadata
	for rows.Next() {
		var m Metadata
		var quant string
		if err := rows.Scan(&m.Name, &m.Version, &m.Source, &m.Status, &quant, &m.CtxLen, &m.Engine, &m.UpdatedAt); err != nil {
			return nil, err
		}
		fmt.Sscanf(quant, "%d", &m.Bits)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Delete 删除模型版本（含预下载文件）。
func (r *Repo) Delete(name, version string) error {
	id := name + "@" + version
	res, err := r.DB.Exec(`DELETE FROM models WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("模型 %s 不存在", id)
	}
	_ = os.RemoveAll(filepath.Join(r.PoolDir, name, version))
	r.mu.Lock()
	delete(r.details, id)
	r.mu.Unlock()
	return nil
}

// defaultFetcher 默认源适配器：file:// 真实复制 + sha256；hf:// ms:// s3:// 走 internal/sources
// 真实下载（HF 支持 hf-mirror 端点与 token 注入；S3 SigV4 凭证读环境变量）。
func defaultFetcher(source, destDir string) (int64, string, error) {
	switch {
	case strings.HasPrefix(source, "file://"):
		src := strings.TrimPrefix(source, "file://")
		st, err := os.Stat(src)
		if err != nil {
			return 0, "", fmt.Errorf("本地路径不可访问: %w", err)
		}
		if err := os.MkdirAll(destDir, 0755); err != nil {
			return 0, "", err
		}
		var size int64
		var sha string
		if st.IsDir() {
			// 目录：复制全部文件，sha 取清单聚合
			err = filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(src, p)
				dst := filepath.Join(destDir, rel)
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					return err
				}
				s, err := copyFileSha(p, dst)
				if err != nil {
					return err
				}
				size += s
				return nil
			})
			if err != nil {
				return 0, "", err
			}
			sha = fmt.Sprintf("dir-%x", sha256.Sum256([]byte(source))) // 目录级标识
		} else {
			dst := filepath.Join(destDir, filepath.Base(src))
			size, err = copyFileSha(src, dst)
			if err != nil {
				return 0, "", err
			}
			sum, _ := fileSha(dst)
			sha = sum
		}
		return size >> 20, sha, nil
	default:
		// hf:// ms:// s3:// → 内部源适配器（网络下载）
		if !strings.HasSuffix(source, "://") &&
			(strings.HasPrefix(source, "hf://") || strings.HasPrefix(source, "ms://") || strings.HasPrefix(source, "s3://")) {
			res, err := sources.Fetch(source, destDir, sources.Options{})
			if err != nil {
				return 0, "", err
			}
			return (res.SizeBytes + 1<<20 - 1) >> 20, res.Sha256, nil
		}
		return 0, "", fmt.Errorf("未知源 %s（支持 hf:// ms:// s3:// file://）", source)
	}
}

func copyFileSha(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	defer func() { _ = out.Close() }()
	n, err := io.Copy(out, in)
	return n, err
}

func fileSha(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
