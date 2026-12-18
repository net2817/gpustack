package console

// lora_console_test.go：LoRA 端点（未注入 501 / 注入后走真实 lora.Registry）。

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-stack-cloud/internal/lora"
)

func loraReg(t *testing.T) *lora.Registry {
	t.Helper()
	dir := t.TempDir()
	w := filepath.Join(dir, "weights")
	if err := os.MkdirAll(w, 0755); err != nil {
		t.Fatal(err)
	}
	// file:// 源经 lora 内置 fetcher？Registry.Fetcher 需注入——测试注入本地复制。
	r, err := lora.NewRegistry(testDB(t), filepath.Join(dir, "pool"))
	if err != nil {
		t.Fatal(err)
	}
	r.Fetcher = func(source, dest string) (int64, string, error) {
		if err := os.MkdirAll(dest, 0755); err != nil {
			return 0, "", err
		}
		return 1, "sha", os.WriteFile(filepath.Join(dest, "adapter_model.safetensors"), []byte("w"), 0644)
	}
	return r
}

func TestLoraEndpoints(t *testing.T) {
	c, _ := depsFor(t)
	reg := loraReg(t)
	c.deps.ListLora = func(base string) (any, error) { return reg.List(base) }
	c.deps.RegisterLora = func(raw []byte) (any, error) {
		var a lora.Adapter
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		return reg.Register(a)
	}
	c.deps.DeleteLora = func(name, version string) error { return reg.Delete(name, version) }

	// 注册
	r := httptest.NewRequest("POST", "/api/lora",
		strings.NewReader(`{"name":"med-lora","version":"v1","base_model":"qwen3-8b","source":"file:///tmp","rank":16}`))
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("注册 %d: %s", w.Code, w.Body.String())
	}

	// 列表（含刚注册的 importing/ready）
	r2 := httptest.NewRequest("GET", "/api/lora?base_model=qwen3-8b", nil)
	r2.Header.Set("X-API-Key", "admin-key-1")
	w2 := httptest.NewRecorder()
	c.ServeHTTP(w2, r2)
	if w2.Code != 200 {
		t.Fatalf("列表 %d", w2.Code)
	}
	var list []*lora.Adapter
	if err := json.Unmarshal(w2.Body.Bytes(), &list); err != nil {
		t.Fatalf("响应非 JSON: %v", err)
	}
	if len(list) != 1 || list[0].Name != "med-lora" {
		t.Errorf("列表不符: %+v", list)
	}

	// 校验错误透传（rank 越界）
	r3 := httptest.NewRequest("POST", "/api/lora",
		strings.NewReader(`{"name":"bad","version":"v1","base_model":"b","source":"file:///tmp","rank":999}`))
	r3.Header.Set("X-API-Key", "admin-key-1")
	w3 := httptest.NewRecorder()
	c.ServeHTTP(w3, r3)
	if w3.Code != 500 || !strings.Contains(w3.Body.String(), "rank") {
		t.Errorf("rank 校验应报错: %d %s", w3.Code, w3.Body.String())
	}

	// 删除
	r4 := httptest.NewRequest("DELETE", "/api/lora/med-lora/v1", nil)
	r4.Header.Set("X-API-Key", "admin-key-1")
	w4 := httptest.NewRecorder()
	c.ServeHTTP(w4, r4)
	if w4.Code != 200 {
		t.Fatalf("删除 %d: %s", w4.Code, w4.Body.String())
	}
	r5 := httptest.NewRequest("GET", "/api/lora", nil)
	r5.Header.Set("X-API-Key", "admin-key-1")
	w5 := httptest.NewRecorder()
	c.ServeHTTP(w5, r5)
	var list2 []*lora.Adapter
	_ = json.Unmarshal(w5.Body.Bytes(), &list2)
	if len(list2) != 0 {
		t.Errorf("删除后应为空: %+v", list2)
	}
}

func TestLoraEndpointsNotInjected(t *testing.T) {
	c, _ := depsFor(t)
	cases := []struct{ method, path string }{
		{"GET", "/api/lora"},
		{"POST", "/api/lora"},
		{"DELETE", "/api/lora/a/v1"},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != 501 {
			t.Errorf("%s %s 未注入应 501，得到 %d", tc.method, tc.path, w.Code)
		}
	}
}
