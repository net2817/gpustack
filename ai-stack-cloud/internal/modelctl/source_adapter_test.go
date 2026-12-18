package modelctl

// source_adapter_test.go：SourcesFetcher 适配层测试（httptest 假源）。
//
// 覆盖：hf:// 整仓/revision+子目录/单文件、302 重定向下载、404/401 明确报错、
// ms://（官方 raw 端点 + Token）、未知 scheme 报错、file:// 路由保留、
// 以及 Repo.Import → prefetch → WaitReady 全链路。
// sources 包自身的协议细节（SigV4、子目录递归等）由 internal/sources 的测试守护。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack-cloud/internal/sources"
)

// mockHF：HF API 形态假源（tree 按目录、resolve 走 302 到 CDN）。
func mockHF(t *testing.T) *httptest.Server {
	t.Helper()
	weights := strings.Repeat("W", 2<<20) // 2MiB
	mux := http.NewServeMux()
	mux.HandleFunc("/api/models/org/repo/tree/", func(w http.ResponseWriter, r *http.Request) {
		// /api/models/org/repo/tree/{rev}[/{sub}]
		rest := strings.TrimPrefix(r.URL.Path, "/api/models/org/repo/tree/")
		rev, sub := rest, ""
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			rev, sub = rest[:i], rest[i+1:]
		}
		if rev != "main" && rev != "v9" {
			http.Error(w, "revision not found", 404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case sub == "weights":
			fmt.Fprint(w, `[{"path":"weights/w.bin","type":"file","size":2097152}]`)
		case sub == "config.json":
			fmt.Fprint(w, `[{"path":"config.json","type":"file","size":22}]`)
		case sub != "":
			http.Error(w, "subpath not found", 404)
		default:
			fmt.Fprint(w, `[{"path":"config.json","type":"file","size":22},{"path":"weights","type":"directory"}]`)
		}
	})
	mux.HandleFunc("/cdn/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/cdn/org/repo/resolve/")
		if p == "v9/config.json" || p == "main/config.json" {
			_, _ = w.Write([]byte(`{"model_type":"qwen2"}`))
			return
		}
		_, _ = w.Write([]byte(weights))
	})
	mux.HandleFunc("/org/repo/resolve/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/org/repo/resolve/main/") && !strings.HasPrefix(r.URL.Path, "/org/repo/resolve/v9/") {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/cdn"+r.URL.Path, 302)
	})
	return httptest.NewServer(mux)
}

func mustFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func wantMB(total int64) int64 {
	mb := total >> 20
	if mb == 0 && total > 0 {
		mb = 1
	}
	return mb
}

func TestAdapterHFWholeRepo(t *testing.T) {
	srv := mockHF(t)
	defer srv.Close()
	f := SourcesFetcher(sources.Options{HFEndpoint: srv.URL, Concurrency: 2})
	dest := t.TempDir()
	sizeMB, sha, err := f("hf://org/repo", dest)
	if err != nil {
		t.Fatalf("hf 整仓: %v", err)
	}
	if sizeMB != 2 { // 22B + 2MiB → 2MB
		t.Errorf("sizeMB=%d，期望 2", sizeMB)
	}
	if len(sha) != 64 || strings.Contains(sha, "dir-") {
		t.Errorf("聚合 sha 应为 64 位十六进制: %s", sha)
	}
	got := mustFiles(t, dest)
	if got["config.json"] != `{"model_type":"qwen2"}` || len(got["weights/w.bin"]) != 2<<20 {
		t.Fatalf("落盘内容不符: %v", got)
	}
	// 确定性：同源两次 sha 一致
	_, sha2, _ := f("hf://org/repo", t.TempDir())
	if sha2 != sha {
		t.Errorf("清单哈希不确定: %s vs %s", sha, sha2)
	}
}

func TestAdapterHFSubdirAndFile(t *testing.T) {
	srv := mockHF(t)
	defer srv.Close()
	f := SourcesFetcher(sources.Options{HFEndpoint: srv.URL})
	dest := t.TempDir()
	sizeMB, _, err := f("hf://org/repo@v9/weights", dest)
	if err != nil {
		t.Fatalf("revision+子目录: %v", err)
	}
	got := mustFiles(t, dest)
	if len(got) != 1 || got["w.bin"] == "" {
		t.Fatalf("子目录应剥前缀落 1 个文件: %v", got)
	}
	if sizeMB != 2 {
		t.Errorf("sizeMB=%d", sizeMB)
	}
	// 单文件：sha = 文件哈希
	dest2 := t.TempDir()
	_, sha, err := f("hf://org/repo@v9/config.json", dest2)
	if err != nil {
		t.Fatalf("单文件: %v", err)
	}
	got2 := mustFiles(t, dest2)
	if len(got2) != 1 || got2["config.json"] != `{"model_type":"qwen2"}` {
		t.Fatalf("单文件落盘不符: %v", got2)
	}
	if len(sha) != 64 {
		t.Errorf("单文件 sha=%s", sha)
	}
}

func TestAdapterHFErrors(t *testing.T) {
	srv := mockHF(t)
	defer srv.Close()
	f := SourcesFetcher(sources.Options{HFEndpoint: srv.URL})
	if _, _, err := f("hf://org/repo@ghost", t.TempDir()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("revision 404 语义不符: %v", err)
	}
	if _, _, err := f("hf://org/repo@v9/nonexist", t.TempDir()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("子路径 404 语义不符: %v", err)
	}
	// 鉴权 401
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-1" {
			http.Error(w, "unauthorized", 401)
			return
		}
		fmt.Fprint(w, `[{"path":"a.txt","type":"file","size":1}]`)
	}))
	defer authSrv.Close()
	f2 := SourcesFetcher(sources.Options{HFEndpoint: authSrv.URL})
	if _, _, err := f2("hf://org/repo", t.TempDir()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("401 语义不符: %v", err)
	}
	f3 := SourcesFetcher(sources.Options{HFEndpoint: authSrv.URL, HFToken: "sk-1"})
	if _, _, err := f3("hf://org/repo", t.TempDir()); err != nil {
		t.Errorf("带 Token 应成功: %v", err)
	}
}

// mockMS：ModelScope 形态假源（files 清单 + repo?FilePath raw 下载，Token 必填）。
func mockMS(t *testing.T, needToken string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/models/org/model/repo/files", func(w http.ResponseWriter, r *http.Request) {
		if needToken != "" && r.Header.Get("Authorization") != "Bearer "+needToken {
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.URL.Query().Get("Revision") != "master" {
			http.Error(w, "bad revision", 404)
			return
		}
		fmt.Fprint(w, `{"Data":{"Files":[{"Path":"config.json","Type":"blob","Size":9},{"Path":"w.bin","Type":"blob","Size":1048576}]}}`)
	})
	mux.HandleFunc("/api/v1/models/org/model/repo", func(w http.ResponseWriter, r *http.Request) {
		if needToken != "" && r.Header.Get("Authorization") != "Bearer "+needToken {
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.URL.Query().Get("Revision") != "master" {
			http.Error(w, "bad revision", 404)
			return
		}
		if r.URL.Query().Get("FilePath") == "config.json" {
			_, _ = w.Write([]byte(`ms-config`))
			return
		}
		_, _ = w.Write([]byte(strings.Repeat("S", 1<<20)))
	})
	return httptest.NewServer(mux)
}

func TestAdapterMS(t *testing.T) {
	srv := mockMS(t, "ms-tok")
	defer srv.Close()
	f := SourcesFetcher(sources.Options{MSEndpoint: srv.URL, MSToken: "ms-tok"})
	dest := t.TempDir()
	sizeMB, _, err := f("ms://org/model@master", dest)
	if err != nil {
		t.Fatalf("ms 整仓: %v", err)
	}
	if sizeMB != 1 {
		t.Errorf("sizeMB=%d，期望 1", sizeMB)
	}
	got := mustFiles(t, dest)
	if got["config.json"] != "ms-config" || len(got["w.bin"]) != 1<<20 {
		t.Fatalf("ms 落盘不符: %v", got)
	}
	// 缺 Token → 401 明确报错
	f2 := SourcesFetcher(sources.Options{MSEndpoint: srv.URL})
	if _, _, err := f2("ms://org/model", t.TempDir()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("ms 缺 Token 应 401: %v", err)
	}
}

func TestAdapterRouting(t *testing.T) {
	srv := mockHF(t)
	defer srv.Close()
	f := SourcesFetcher(sources.Options{HFEndpoint: srv.URL})
	// 未知 scheme
	if _, _, err := f("gs://bucket/k", t.TempDir()); err == nil || !strings.Contains(err.Error(), "未知源 scheme") {
		t.Errorf("未知 scheme 报错不符: %v", err)
	}
	// file:// 保留本地复制
	local := filepath.Join(t.TempDir(), "w.bin")
	if err := os.WriteFile(local, []byte("local-weights"), 0644); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if _, _, err := f("file://"+local, dest); err != nil {
		t.Fatalf("file:// 路由应保留: %v", err)
	}
	if got := mustFiles(t, dest); got["w.bin"] != "local-weights" {
		t.Errorf("file:// 内容不符: %v", got)
	}
}

// TestAdapterImportEndToEnd 走 Repo.Import → prefetch → WaitReady 全链路（预下载闭环验收口径）。
func TestAdapterImportEndToEnd(t *testing.T) {
	srv := mockHF(t)
	defer srv.Close()
	r, _ := newRepo(t)
	r.Fetcher = SourcesFetcher(sources.Options{HFEndpoint: srv.URL})
	m, err := r.Import(Metadata{Name: "qwen-8b", Version: "hf1", Source: "hf://org/repo@v9/weights", ParamsB: 8, Engine: "vllm"})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if m.Status != StatusImporting {
		t.Errorf("导入态应为 importing，得到 %s", m.Status)
	}
	done, err := r.WaitReady("qwen-8b", "hf1", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if done.SizeMB != 2 {
		t.Errorf("SizeMB=%d，期望 2", done.SizeMB)
	}
	if len(done.Sha256) != 64 {
		t.Errorf("Sha256=%s", done.Sha256)
	}
	got := mustFiles(t, filepath.Join(r.PoolDir, "qwen-8b", "hf1"))
	if len(got) != 1 || len(got["w.bin"]) != 2<<20 {
		t.Errorf("预下载池内容不符: %v", got)
	}
}
