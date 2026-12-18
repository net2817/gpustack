package sources

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// ---------- 假 HuggingFace ----------

func newFakeHF(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	// tree API：模型含 1 个目录（含 1 文件）+ 1 个根文件（LFS 大文件标记）
	mux.HandleFunc("/api/models/org/model/tree/main", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[
			{"path":"config.json","type":"file","size":20},
			{"path":"weights","type":"directory"}
		]`)
	})
	mux.HandleFunc("/api/models/org/model/tree/main/weights", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"path":"weights/model.safetensors","type":"file","size":1048576}]`)
	})
	mux.HandleFunc("/org/model/resolve/main/config.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"model_type":"qwen2"}`)
	})
	mux.HandleFunc("/org/model/resolve/main/weights/model.safetensors", func(w http.ResponseWriter, r *http.Request) {
		// 1MiB 伪权重
		buf := make([]byte, 1048576)
		for i := range buf {
			buf[i] = byte(i % 251)
		}
		_, _ = w.Write(buf)
	})
	return httptest.NewServer(mux)
}

func TestFetch_HF(t *testing.T) {
	srv := newFakeHF(t)
	defer srv.Close()
	dest := t.TempDir()
	res, err := Fetch("hf://org/model", dest, Options{HFEndpoint: srv.URL})
	if err != nil {
		t.Fatalf("HF 拉取失败: %v", err)
	}
	if len(res.Files) != 2 {
		t.Fatalf("应拉取 2 个文件，得到 %d", len(res.Files))
	}
	// 相对路径校验（子目录 → weights/model.safetensors）
	found := map[string]bool{}
	for _, f := range res.Files {
		found[f.RelPath] = true
	}
	if !found["config.json"] || !found["weights/model.safetensors"] {
		t.Errorf("文件清单错误: %+v", res.Files)
	}
	var sum int64
	for _, f := range res.Files {
		sum += f.Size
	}
	if res.SizeBytes != sum {
		t.Errorf("总大小错误: %d", res.SizeBytes)
	}
	if _, err := os.Stat(filepath.Join(dest, "weights/model.safetensors")); err != nil {
		t.Errorf("文件未落盘: %v", err)
	}
	// 确定性：同源两次拉取 sha 一致
	res2, err := Fetch("hf://org/model", t.TempDir(), Options{HFEndpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Sha256 != res.Sha256 {
		t.Errorf("清单哈希不确定: %s vs %s", res.Sha256, res2.Sha256)
	}
}

func TestFetch_HF_RevisionAndSubpath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/tree/v2/weights"):
			fmt.Fprint(w, `[{"path":"weights/w.bin","type":"file","size":10}]`)
		case strings.Contains(r.URL.Path, "/tree/v2"):
			fmt.Fprint(w, `[{"path":"weights","type":"directory"}]`)
		case strings.Contains(r.URL.Path, "/resolve/v2/weights/w.bin"):
			fmt.Fprint(w, "0123456789")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dest := t.TempDir()
	res, err := Fetch("hf://org/model@v2/weights", dest, Options{HFEndpoint: srv.URL})
	if err != nil {
		t.Fatalf("带 revision+subpath 拉取失败: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].RelPath != "w.bin" {
		t.Errorf("subpath 剥离错误: %+v", res.Files)
	}
}

func TestFetch_HF_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, err := Fetch("hf://no/repo", t.TempDir(), Options{HFEndpoint: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("404 应明确报错: %v", err)
	}
}

// ---------- 假 ModelScope ----------

func newFakeMS(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/models/org/model/repo/files", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"Data":{"Files":[
			{"Path":"README.md","Type":"blob","Size":12},
			{"Path":"model.bin","Type":"blob","Size":1024}
		]}}`)
	})
	mux.HandleFunc("/api/v1/models/org/model/repo", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("Revision") != "master" {
			http.Error(w, "bad revision", 404)
			return
		}
		files := map[string]string{"README.md": "# test model", "model.bin": string(make([]byte, 1024))}
		body, ok := files[r.URL.Query().Get("FilePath")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	})
	return httptest.NewServer(mux)
}

func TestFetch_MS(t *testing.T) {
	srv := newFakeMS(t)
	defer srv.Close()
	res, err := Fetch("ms://org/model", t.TempDir(), Options{MSEndpoint: srv.URL})
	if err != nil {
		t.Fatalf("MS 拉取失败: %v", err)
	}
	if len(res.Files) != 2 || res.SizeBytes != 12+1024 {
		t.Errorf("MS 结果错误: %+v", res.Files)
	}
}

func TestFetch_MS_BadRepo(t *testing.T) {
	srv := newFakeMS(t)
	defer srv.Close()
	_, err := Fetch("ms://no-slash", t.TempDir(), Options{MSEndpoint: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "缺少仓库标识") {
		t.Errorf("非 org/model 形式应明确报错: %v", err)
	}
}

// ---------- 假 MinIO（S3 SigV4） ----------

func newFakeMinIO(t *testing.T, denySig bool) *httptest.Server {
	var seenSig atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/bucket", func(w http.ResponseWriter, r *http.Request) {
		// 校验 SigV4 头
		if r.Header.Get("Authorization") == "" || !strings.Contains(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
			if denySig {
				w.WriteHeader(403)
				return
			}
		}
		if strings.Contains(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
			seenSig.Store(true)
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<?xml version="1.0"?><ListBucketResult>
			<Contents><Key>models/qwen/config.json</Key></Contents>
			<Contents><Key>models/qwen/weights.bin</Key></Contents>
		</ListBucketResult>`)
	})
	mux.HandleFunc("/bucket/models/qwen/config.json", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
			w.WriteHeader(403)
			return
		}
		fmt.Fprint(w, `{"ok":1}`)
	})
	mux.HandleFunc("/bucket/models/qwen/weights.bin", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
			w.WriteHeader(403)
			return
		}
		_, _ = w.Write(make([]byte, 2048))
	})
	t.Cleanup(func() {})
	return httptest.NewServer(mux)
}

func TestFetch_S3_MinIO(t *testing.T) {
	srv := newFakeMinIO(t, false)
	defer srv.Close()
	t.Setenv("AWS_S3_ENDPOINT", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test-ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-sk")

	dest := t.TempDir()
	res, err := Fetch("s3://bucket/models/qwen", dest, Options{})
	if err != nil {
		t.Fatalf("S3 拉取失败: %v", err)
	}
	if len(res.Files) != 2 {
		t.Fatalf("应 2 个对象，得到 %d: %+v", len(res.Files), res.Files)
	}
	if res.Files[0].RelPath != "config.json" {
		t.Errorf("prefix 剥离错误: %+v", res.Files[0])
	}
	if _, err := os.Stat(filepath.Join(dest, "weights.bin")); err != nil {
		t.Errorf("对象未落盘: %v", err)
	}
}

func TestFetch_S3_NoCred(t *testing.T) {
	srv := newFakeMinIO(t, true)
	defer srv.Close()
	t.Setenv("AWS_S3_ENDPOINT", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	_, err := Fetch("s3://bucket/prefix", t.TempDir(), Options{})
	if err == nil {
		t.Fatal("无凭证应失败（假服务端对非 SigV4 请求回 403）")
	}
}

// ---------- Parse ----------

func TestParse(t *testing.T) {
	cases := []struct {
		in                     string
		scheme, repo, rev, sub string
	}{
		{"hf://org/model", "hf", "org/model", "", ""},
		{"hf://org/model@v2", "hf", "org/model", "v2", ""},
		{"hf://org/model@v2/weights", "hf", "org/model", "v2", "weights"},
		{"ms://org/model@master", "ms", "org/model", "master", ""},
		{"s3://bucket/key/file", "s3", "bucket", "", "key/file"},
		{"file:///data/m", "file", "/data/m", "", ""},
	}
	for _, c := range cases {
		scheme, repo, rev, sub, err := Parse(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if scheme != c.scheme || repo != c.repo || rev != c.rev || sub != c.sub {
			t.Errorf("%s: 得到 (%s,%s,%s,%s) 期望 (%s,%s,%s,%s)",
				c.in, scheme, repo, rev, sub, c.scheme, c.repo, c.rev, c.sub)
		}
	}
	if _, _, _, _, err := Parse("no-scheme"); err == nil {
		t.Error("无 scheme 应报错")
	}
}
