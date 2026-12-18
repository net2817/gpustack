package console

// catalog_console_test.go：模型目录端点（N-7）。
// 未注入 → 501；注入 → 列表 + 预填（真实 catalog 包）。

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-stack-cloud/internal/catalog"
	"ai-stack-cloud/internal/modelctl"
)

func TestCatalogEndpointsNotInjected(t *testing.T) {
	c, _ := depsFor(t) // Deps 无 ListCatalog/CatalogPrefill
	for _, p := range []string{"/api/catalog", "/api/catalog/qwen3-4b/prefill?version=v1"} {
		r := httptest.NewRequest("GET", p, nil)
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != 501 {
			t.Errorf("%s 未注入应 501，得到 %d", p, w.Code)
		}
	}
}

func TestCatalogEndpoints(t *testing.T) {
	c, _ := depsFor(t)
	cat := catalog.Default()
	c.deps.ListCatalog = func(q string) (any, error) {
		return cat.Search(q), nil
	}
	c.deps.CatalogPrefill = func(name, version string) (any, error) {
		e, ok := cat.Lookup(name)
		if !ok {
			return nil, fmt.Errorf("目录条目 %s 不存在", name)
		}
		return e.Prefill(version), nil
	}

	// 列表（带过滤）
	r := httptest.NewRequest("GET", "/api/catalog?q=qwen3", nil)
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("catalog 列表 %d: %s", w.Code, w.Body.String())
	}
	var resp []catalog.Entry
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if len(resp) != 3 {
		t.Errorf("qwen3 应命中 3 条，得到 %d", len(resp))
	}

	// 预填
	r2 := httptest.NewRequest("GET", "/api/catalog/qwen3-embedding-4b/prefill?version=20261216", nil)
	r2.Header.Set("X-API-Key", "admin-key-1")
	w2 := httptest.NewRecorder()
	c.ServeHTTP(w2, r2)
	if w2.Code != 200 {
		t.Fatalf("prefill %d: %s", w2.Code, w2.Body.String())
	}
	var resp2 modelctl.Metadata
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if resp2.Name != "qwen3-embedding-4b" || resp2.Version != "20261216" ||
		resp2.Source != "hf://Qwen/Qwen3-Embedding-4B" {
		t.Errorf("预填结果不符: %+v", resp2)
	}

	// 未知条目 → 500（console 错误语义）
	r3 := httptest.NewRequest("GET", "/api/catalog/nope/prefill", nil)
	r3.Header.Set("X-API-Key", "admin-key-1")
	w3 := httptest.NewRecorder()
	c.ServeHTTP(w3, r3)
	if w3.Code != 500 || !strings.Contains(w3.Body.String(), "不存在") {
		t.Errorf("未知条目应报错，得到 %d: %s", w3.Code, w3.Body.String())
	}

	// 审计已记录目录读操作（GET 不入审计，只验响应即可）
}
