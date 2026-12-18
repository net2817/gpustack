package console

// orgusage_console_test.go：组织成员/组/用量聚合端点契约（未注入 501 / 注入后正常路由）。

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOrgUsageEndpoints(t *testing.T) {
	c, _ := depsFor(t)
	// 未注入 → 501
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/orgs/med/members"},
		{"POST", "/api/orgs/med/members"},
		{"DELETE", "/api/orgs/med/members"},
		{"GET", "/api/orgs/med/groups"},
		{"POST", "/api/groups"},
		{"DELETE", "/api/groups/med-eng"},
		{"GET", "/api/usage/report"},
		{"POST", "/api/usage/rebuild"},
		{"POST", "/api/orgs/med/budget"},
		{"GET", "/api/orgs/med/budget"},
		{"GET", "/api/orgs/med/invoice"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != 501 {
			t.Errorf("%s %s 未注入应 501，得到 %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// 注入假实现
	c.deps.ListOrgMembers = func(org string) (any, error) { return []map[string]string{{"org": org, "username": "alice"}}, nil }
	c.deps.AddOrgMember = func(org string, raw []byte) (any, error) { return "added", nil }
	c.deps.RemoveOrgMember = func(org, username string) error { return nil }
	c.deps.ListGroups = func(org string) (any, error) { return []map[string]any{{"name": "med-eng", "members": 2}}, nil }
	c.deps.AddGroup = func(raw []byte) (any, error) { return "created", nil }
	c.deps.DeleteGroup = func(name string) error { return nil }
	c.deps.UsageReport = func(query string) (any, error) {
		return []map[string]any{{"date": "2026-12-18", "requests": 3}}, nil
	}
	c.deps.UsageRebuild = func() (any, error) { return map[string]int64{"rebuilt_rows": 5}, nil }
	c.deps.SetOrgBudget = func(org string, usd float64) error { return nil }
	c.deps.OrgBudgetStatus = func(org string) (any, error) {
		return map[string]any{"org": org, "budget_usd": 10.0, "month_used_usd": 8.5, "exceeded": false}, nil
	}
	c.deps.OrgInvoice = func(org, month string) (any, error) {
		return map[string]any{"org": org, "month": month, "total_usd": 8.5}, nil
	}

	do := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	if code, _ := do("GET", "/api/orgs/med/members", ""); code != 200 {
		t.Errorf("members 列表应 200，得到 %d", code)
	}
	code, body := do("POST", "/api/orgs/med/members", `{"username":"bob","role":"member"}`)
	if code != 200 {
		t.Errorf("members 添加应 200，得到 %d: %s", code, body)
	}
	code, _ = do("DELETE", "/api/orgs/med/members", `{"username":"bob"}`)
	if code != 200 {
		t.Errorf("members 移除应 200，得到 %d", code)
	}
	code, body = do("GET", "/api/orgs/med/groups", "")
	if code != 200 || !strings.Contains(body, "med-eng") {
		t.Errorf("groups 列表应 200 含组名，得到 %d: %s", code, body)
	}
	code, _ = do("POST", "/api/groups", `{"name":"g1"}`)
	if code != 200 {
		t.Errorf("groups 建组应 200，得到 %d", code)
	}
	code, _ = do("DELETE", "/api/groups/g1", "")
	if code != 200 {
		t.Errorf("groups 删组应 200，得到 %d", code)
	}
	code, body = do("GET", "/api/usage/report?group_by=organization&from=2026-12-01", "")
	if code != 200 || !strings.Contains(body, "requests") {
		t.Errorf("usage/report 应 200 含聚合列，得到 %d: %s", code, body)
	}
	code, body = do("POST", "/api/usage/rebuild", "")
	if code != 200 || !strings.Contains(body, "rebuilt_rows") {
		t.Errorf("usage/rebuild 应 200，得到 %d: %s", code, body)
	}
	code, body = do("POST", "/api/orgs/med/budget", `{"budget_usd":10}`)
	if code != 200 {
		t.Errorf("budget 设置应 200，得到 %d: %s", code, body)
	}
	code, body = do("GET", "/api/orgs/med/budget", "")
	if code != 200 || !strings.Contains(body, "budget_usd") {
		t.Errorf("budget 状态应 200，得到 %d: %s", code, body)
	}
	code, body = do("GET", "/api/orgs/med/invoice?month=2026-12", "")
	if code != 200 || !strings.Contains(body, "total_usd") {
		t.Errorf("invoice 应 200，得到 %d: %s", code, body)
	}
}
