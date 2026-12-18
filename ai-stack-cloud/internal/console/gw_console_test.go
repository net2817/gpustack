package console

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// gw_console_test.go：/api/gwkeys 与 /api/gwadapters 端点契约 + RBAC。

func TestGatewayAdminEndpoints(t *testing.T) {
	c, _ := depsFor(t)
	// 未注入 → 501
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/gwkeys"}, {"POST", "/api/gwkeys"}, {"DELETE", "/api/gwkeys/abc"},
		{"GET", "/api/gwadapters"}, {"POST", "/api/gwadapters"}, {"DELETE", "/api/gwadapters/lora-x"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != 501 {
			t.Errorf("%s %s 未注入应 501，得到 %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	var deletedKey, deletedAdapter string
	c.deps.ListGwKeys = func() (any, error) {
		return []map[string]any{{"key_id": "abc123", "key_masked": "sk-212…-01", "name": "演示业务", "rpm_limit": 60}}, nil
	}
	c.deps.UpsertGwKey = func(raw []byte) (any, error) {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return map[string]any{"ok": true, "key_masked": "sk-new…wxyz", "name": m["name"]}, nil
	}
	c.deps.DeleteGwKey = func(k string) error { deletedKey = k; return nil }
	c.deps.ListGwAdapters = func() (any, error) {
		return []map[string]any{{"adapter": "lora-a", "base": "qwen"}}, nil
	}
	c.deps.UpsertGwAdapter = func(raw []byte) (any, error) { return map[string]any{"ok": true}, nil }
	c.deps.DeleteGwAdapter = func(a string) error { deletedAdapter = a; return nil }

	do := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := do("GET", "/api/gwkeys", ""); code != 200 || !strings.Contains(body, "演示业务") {
		t.Fatalf("GET gwkeys: %d %s", code, body)
	}
	if code, _ := do("POST", "/api/gwkeys", `{"key":"sk-new-123456","name":"新业务"}`); code != 200 {
		t.Fatalf("POST gwkeys 应 200: %d", code)
	}
	if code, _ := do("DELETE", "/api/gwkeys/abc123", ""); code != 200 || deletedKey != "abc123" {
		t.Fatalf("DELETE gwkeys: %d deleted=%q", code, deletedKey)
	}
	if code, _ := do("POST", "/api/gwkeys/abc123", ""); code != 405 {
		t.Errorf("POST /api/gwkeys/<id> 应 405，得到 %d", code)
	}
	if code, body := do("GET", "/api/gwadapters", ""); code != 200 || !strings.Contains(body, "lora-a") {
		t.Fatalf("GET gwadapters: %d %s", code, body)
	}
	if code, _ := do("POST", "/api/gwadapters", `{"adapter":"lora-b","base":"qwen"}`); code != 200 {
		t.Fatalf("POST gwadapters 应 200: %d", code)
	}
	if code, _ := do("DELETE", "/api/gwadapters/lora-a", ""); code != 200 || deletedAdapter != "lora-a" {
		t.Fatalf("DELETE gwadapters: %d deleted=%q", code, deletedAdapter)
	}
	// 审计明细不得含 Key 明文
	list, _ := c.AuditList(20)
	for _, e := range list {
		if e.Op == "gwkeys.upsert" && strings.Contains(e.Detail, "sk-new-123456") {
			t.Errorf("gwkeys.upsert 审计不应含 key 明文: %s", e.Detail)
		}
		if e.Op == "gwkeys.delete" && strings.Contains(e.Detail, "abc123") {
			t.Errorf("gwkeys.delete 审计不应含 key id 明文（应脱敏）: %s", e.Detail)
		}
	}
}

func TestGatewayAdminRBAC(t *testing.T) {
	c := rbacConsole(t)
	c.deps.ListGwKeys = func() (any, error) { return []map[string]any{}, nil }
	c.deps.UpsertGwKey = func(raw []byte) (any, error) { return map[string]any{"ok": true}, nil }
	c.deps.DeleteGwKey = func(k string) error { return nil }
	c.deps.GroupsFromSubject = func(subject string) []string {
		switch subject {
		case "user:boss":
			return []string{"pime-admins"}
		case "user:wang":
			return []string{"pime-sre"}
		case "user:li":
			return []string{"biz-dev"}
		default:
			return []string{"nogroup"}
		}
	}
	sreS, devS := loginAs(t, c, "wang"), loginAs(t, c, "li")
	do := func(sess, method, path string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"key":"k","name":"n"}`))
		r.Header.Set("X-API-Key", sess)
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code
	}
	// 读：sre 可；写：仅 admin（sre/developer 403）
	if code := do(sreS, "GET", "/api/gwkeys"); code != 200 {
		t.Errorf("sre GET gwkeys 应 200，得到 %d", code)
	}
	if code := do(sreS, "POST", "/api/gwkeys"); code != 403 {
		t.Errorf("sre POST gwkeys 应 403（仅 admin），得到 %d", code)
	}
	if code := do(devS, "POST", "/api/gwkeys"); code != 403 {
		t.Errorf("developer POST gwkeys 应 403，得到 %d", code)
	}
}

// 用量成本 / 卡时端点：未注入 501；注入后透传 hours 参数；null 归一为 []。
func TestUsageCostAndGPUHoursEndpoints(t *testing.T) {
	c, _ := depsFor(t)
	for _, p := range []string{"/api/usage/cost", "/api/usage/gpuhours"} {
		r := httptest.NewRequest("GET", p, nil)
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != 501 {
			t.Errorf("%s 未注入应 501，得到 %d", p, w.Code)
		}
	}
	var gotHours int
	c.deps.UsageCost = func(hours int) (any, error) {
		gotHours = hours
		return []map[string]any{{"route": "qwen-route", "model": "m", "requests": 2, "cost_usd": 0.001, "priced": true}}, nil
	}
	c.deps.GPUHours = func(hours int) (any, error) { return nil, nil } // nil → [] 契约
	do := func(path string) (int, string) {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := do("/api/usage/cost?hours=6"); code != 200 || !strings.Contains(body, "qwen-route") || gotHours != 6 {
		t.Fatalf("usage/cost: %d %s hours=%d", code, body, gotHours)
	}
	if code, body := do("/api/usage/gpuhours"); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Fatalf("gpuhours null 应归一为 []: %d %s", code, body)
	}
	// 缺省 hours=0（全部时间）
	_, _ = do("/api/usage/cost")
	if gotHours != 0 {
		t.Errorf("缺省 hours 应为 0，得到 %d", gotHours)
	}
}
