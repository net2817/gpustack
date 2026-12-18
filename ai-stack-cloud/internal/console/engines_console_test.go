package console

// engines_console_test.go：推理后端端点（GGUF 支持）。

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-stack-cloud/internal/engines"
)

func TestEnginesEndpoint(t *testing.T) {
	c, _ := depsFor(t)
	c.deps.ListEngines = func() (any, error) { return engines.Default().List(), nil }

	r := httptest.NewRequest("GET", "/api/engines", nil)
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("engines %d: %s", w.Code, w.Body.String())
	}
	var list []*engines.Backend
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("响应非 JSON: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("应 3 个后端，得到 %d", len(list))
	}
	var lc *engines.Backend
	for _, b := range list {
		if b.Name == "llamacpp" {
			lc = b
		}
	}
	if lc == nil || !contains(lc.Formats, engines.FormatGGUF) {
		t.Errorf("llamacpp 应注册且支持 gguf: %+v", lc)
	}
}

func TestEnginesEndpointNotInjected(t *testing.T) {
	c, _ := depsFor(t)
	r := httptest.NewRequest("GET", "/api/engines", nil)
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 501 || !strings.Contains(w.Body.String(), "engines") {
		t.Errorf("未注入应 501: %d %s", w.Code, w.Body.String())
	}
}

func contains(fs []string, f string) bool {
	for _, x := range fs {
		if x == f {
			return true
		}
	}
	return false
}
