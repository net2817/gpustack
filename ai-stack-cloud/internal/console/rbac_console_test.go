package console

// rbac_console_test.go：A2 RBAC 端到端（登录会话按角色放行/拒绝）。

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-stack-cloud/internal/rbac"
)

// login 以指定用户登录拿会话（AuthProvider 按 user 返回 groups）。
func loginAs(t *testing.T, c *Console, user string) string {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/auth", strings.NewReader(
		`{"user":"`+user+`","secret":"pw"}`))
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("登录 %s: %d %s", user, w.Code, w.Body.String())
	}
	var resp struct {
		Session string `json:"session"`
		Role    string `json:"role"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Session
}

func rbacConsole(t *testing.T) *Console {
	c, _ := depsFor(t)
	c.deps.AuthProvider = func(user, secret string) (string, string, error) {
		return "user:" + user, user, nil // 任意账密可登录（测试）
	}
	c.deps.SetQuota = func(project string, maxGpus, maxJobs int) error { return nil }
	c.deps.ListQuota = func() (any, error) { return nil, nil }
	c.deps.SetRouteWeights = func(route, newModel string, newWeight, oldWeight int) error { return nil }
	c.deps.RoleBindings = &rbac.RoleBindings{
		AdminGroups:     []string{"pime-admins"},
		SREGroups:       []string{"pime-sre"},
		DeveloperGroups: []string{"biz-dev"},
	}
	c.deps.GroupsFromSubject = func(subject string) []string {
		// subject=user:<name> → 组=<name>-group
		return []string{strings.TrimPrefix(subject, "user:") + "-group"}
	}
	return c
}

func TestRBACRoles(t *testing.T) {
	c := rbacConsole(t)
	// 组名与 bindings 映射：zhang→zhang-group 不匹配 → viewer；admin1→admin1-group 不匹配…
	// 直接造组名匹配的用户：wang 在 pime-sre？组是 <user>-group。改 GroupsFromSubject 更可控：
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
	adminSess := loginAs(t, c, "boss")
	sreSess := loginAs(t, c, "wang")
	devSess := loginAs(t, c, "li")
	viewerSess := loginAs(t, c, "zhao")

	do := func(session, method, path string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"max_gpus":4,"max_jobs":2}`))
		r.Header.Set("X-API-Key", session)
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code
	}

	// read：全员可
	for name, sess := range map[string]string{"admin": adminSess, "sre": sreSess, "dev": devSess, "viewer": viewerSess} {
		if code := do(sess, "GET", "/api/nodes"); code != 200 {
			t.Errorf("%s GET nodes 应 200，得到 %d", name, code)
		}
	}
	// write：developer+ 可（models 导入）；viewer 403
	if code := do(devSess, "POST", "/api/models"); code == 403 {
		t.Error("developer POST models 不应 403")
	}
	if code := do(viewerSess, "POST", "/api/models"); code != 403 {
		t.Errorf("viewer POST models 应 403，得到 %d", code)
	}
	// admin 档（删除）：sre 可、developer 403
	if code := do(sreSess, "DELETE", "/api/models/x/v1"); code == 403 {
		t.Error("sre DELETE models 不应 403")
	}
	if code := do(devSess, "DELETE", "/api/models/x/v1"); code != 403 {
		t.Errorf("developer DELETE models 应 403，得到 %d", code)
	}
	// StrictAdmin（配额 PUT / 权重热更）：仅 admin
	if code := do(sreSess, "PUT", "/api/quota/p1"); code != 403 {
		t.Errorf("sre PUT quota 应 403（仅管理员），得到 %d", code)
	}
	if code := do(adminSess, "PUT", "/api/quota/p1"); code == 403 {
		t.Error("admin PUT quota 不应 403")
	}
	if code := do(adminSess, "POST", "/api/releases/weights"); code == 403 {
		t.Error("admin 权重热更不应 403")
	}
	// 拒绝已入审计
	c.Audit("rbac-test", "rbac.verify", "done")
}

func TestRBACLocalKeyStillAdmin(t *testing.T) {
	// 向后兼容：管理 Key 直用 = admin（配额/热更都能做），RBAC 注入不影响旧部署
	c := rbacConsole(t)
	r := httptest.NewRequest("PUT", "/api/quota/p1", strings.NewReader(`{"max_gpus":4,"max_jobs":2}`))
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code == 403 {
		t.Fatalf("管理 Key 直用应仍为 admin: %d %s", w.Code, w.Body.String())
	}
}

func TestRBACUnknownSessionRejected(t *testing.T) {
	c := rbacConsole(t)
	// 伪造票据（非管理 Key、非有效会话）→ auth() 401（认证先于授权）
	r := httptest.NewRequest("GET", "/api/nodes", nil)
	r.Header.Set("X-API-Key", "forged-session")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Errorf("伪造会话应 401，得到 %d", w.Code)
	}
}
