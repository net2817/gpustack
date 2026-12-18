package console

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-stack-cloud/internal/catalog"
	"ai-stack-cloud/internal/deployment"
)

// catalogDefault 测试用目录（内置种子）。
func catalogDefault() *catalog.Catalog { return catalog.Default() }

// deployment_console_test.go：/api/deployments 端点契约 + RBAC 档位。

func TestDeploymentsEndpoints(t *testing.T) {
	c, _ := depsFor(t)
	// 未注入 → 501
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/deployments"},
		{"POST", "/api/deployments"},
		{"DELETE", "/api/deployments/qwen-prod"},
		{"POST", "/api/deployments/qwen-prod/scale"},
		{"POST", "/api/deployments/qwen-prod/restart"},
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
	dep := &deployment.Deployment{
		ID: 1, Spec: deployment.Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Engine: "vllm", Replicas: 2},
		Status: deployment.StatusRunning, Desired: 2, Ready: 2,
		Replicas: []deployment.Replica{{Deployment: "qwen-prod", Index: 0, NodeID: "gpu01", Port: 40001, Endpoint: "http://gpu01:40001", Status: deployment.ReplicaRunning}},
	}
	c.deps.ListDeployments = func() (any, error) { return []*deployment.Deployment{dep}, nil }
	c.deps.CreateDeployment = func(raw []byte) (any, error) {
		var sp deployment.Spec
		if err := json.Unmarshal(raw, &sp); err != nil {
			return nil, err
		}
		return &deployment.Deployment{Spec: sp, Status: deployment.StatusPending}, nil
	}
	c.deps.ScaleDeployment = func(name string, replicas int) (any, error) {
		dep.Spec.Replicas = replicas
		return dep, nil
	}
	c.deps.RestartDeployment = func(name string) (any, error) { return dep, nil }
	c.deps.DeleteDeployment = func(name string) error { return nil }

	do := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := do("GET", "/api/deployments", ""); code != 200 || !strings.Contains(body, "qwen-prod") {
		t.Fatalf("GET 列表: %d %s", code, body)
	}
	if code, body := do("GET", "/api/deployments/qwen-prod", ""); code != 200 || !strings.Contains(body, `"desired_replicas":2`) {
		t.Fatalf("GET 单个: %d %s", code, body)
	}
	if code, _ := do("GET", "/api/deployments/nope", ""); code != 404 {
		t.Errorf("未知部署应 404，得到 %d", code)
	}
	if code, body := do("POST", "/api/deployments", `{"name":"new-dep","model":"qwen","version":"v1","replicas":1}`); code != 200 || !strings.Contains(body, "new-dep") {
		t.Fatalf("POST 创建: %d %s", code, body)
	}
	if code, _ := do("POST", "/api/deployments/qwen-prod/scale", `{"replicas":3}`); code != 200 {
		t.Fatalf("POST scale 应 200: %d", code)
	}
	if code, _ := do("POST", "/api/deployments/qwen-prod/scale", `{"replicas":-1}`); code != 400 {
		t.Errorf("负副本数应 400，得到 %d", code)
	}
	if code, _ := do("POST", "/api/deployments/qwen-prod/restart", `{}`); code != 200 {
		t.Fatalf("POST restart 应 200: %d", code)
	}
	if code, _ := do("DELETE", "/api/deployments/qwen-prod", ""); code != 200 {
		t.Fatalf("DELETE 应 200: %d", code)
	}
	// 写操作留审计
	list, _ := c.AuditList(20)
	found := false
	for _, e := range list {
		if e.Op == "deployments.create" {
			found = true
		}
	}
	if !found {
		t.Errorf("deployments.create 应入审计: %+v", list)
	}
}

func TestDeploymentsRBAC(t *testing.T) {
	c := rbacConsole(t)
	c.deps.ListDeployments = func() (any, error) { return []*deployment.Deployment{}, nil }
	c.deps.CreateDeployment = func(raw []byte) (any, error) { return map[string]any{"ok": true}, nil }
	c.deps.ScaleDeployment = func(name string, replicas int) (any, error) { return map[string]any{"ok": true}, nil }
	c.deps.RestartDeployment = func(name string) (any, error) { return map[string]any{"ok": true}, nil }
	c.deps.DeleteDeployment = func(name string) error { return nil }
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
	adminS, sreS, devS, viewerS := loginAs(t, c, "boss"), loginAs(t, c, "wang"), loginAs(t, c, "li"), loginAs(t, c, "zhao")
	do := func(sess, method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-API-Key", sess)
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code
	}
	// 读：全员可
	if code := do(viewerS, "GET", "/api/deployments", ""); code != 200 {
		t.Errorf("viewer GET 应 200，得到 %d", code)
	}
	// 创建：developer+ 可，viewer 403
	if code := do(devS, "POST", "/api/deployments", `{"name":"a","model":"m","version":"v1","replicas":1}`); code == 403 {
		t.Error("developer POST /api/deployments 不应 403")
	}
	if code := do(viewerS, "POST", "/api/deployments", `{"name":"a","model":"m","version":"v1","replicas":1}`); code != 403 {
		t.Errorf("viewer POST /api/deployments 应 403，得到 %d", code)
	}
	// 扩缩/重启/删除：sre+ 可，developer 403
	if code := do(devS, "POST", "/api/deployments/a/scale", `{"replicas":2}`); code != 403 {
		t.Errorf("developer scale 应 403，得到 %d", code)
	}
	if code := do(sreS, "POST", "/api/deployments/a/scale", `{"replicas":2}`); code == 403 {
		t.Error("sre scale 不应 403")
	}
	if code := do(sreS, "DELETE", "/api/deployments/a", ""); code == 403 {
		t.Error("sre DELETE 不应 403")
	}
	if code := do(adminS, "POST", "/api/deployments/a/restart", `{}`); code == 403 {
		t.Error("admin restart 不应 403")
	}
}

// 一键部署：目录 Prefill → 导入模型 → 创建 Deployment。
func TestCatalogDeployOneClick(t *testing.T) {
	c, _ := depsFor(t)
	cat := catalogDefault()
	var imported, created bool
	c.deps.ListCatalog = func(q string) (any, error) { return cat.Search(q), nil }
	c.deps.CatalogPrefill = func(name, version string) (any, error) {
		e, ok := cat.Lookup(name)
		if !ok {
			return nil, fmt.Errorf("目录中不存在模型 %s", name)
		}
		return e.Prefill(version), nil
	}
	c.deps.ImportModel = func(raw []byte) (any, error) {
		imported = true
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["name"] != "qwen3-embedding-4b" || m["source"] != "hf://Qwen/Qwen3-Embedding-4B" {
			t.Errorf("导入元数据不对: %v", m)
		}
		return m, nil
	}
	c.deps.CreateDeployment = func(raw []byte) (any, error) {
		created = true
		var sp deployment.Spec
		if err := json.Unmarshal(raw, &sp); err != nil {
			return nil, err
		}
		if sp.Name != "qwen3-embedding-4b" || sp.Replicas != 2 || sp.Version != "20261217" || sp.Model != "qwen3-embedding-4b" {
			t.Errorf("Deployment spec 不对: %+v", sp)
		}
		return &deployment.Deployment{Spec: sp, Status: deployment.StatusPending}, nil
	}
	r := httptest.NewRequest("POST", "/api/catalog/qwen3-embedding-4b/deploy", strings.NewReader(`{"version":"20261217","replicas":2}`))
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("一键部署应 200: %d %s", w.Code, w.Body.String())
	}
	if !imported || !created {
		t.Errorf("应同时导入模型并创建 Deployment: imported=%v created=%v", imported, created)
	}
	// 目录不存在 → 500
	r2 := httptest.NewRequest("POST", "/api/catalog/no-such-model/deploy", strings.NewReader(`{}`))
	r2.Header.Set("X-API-Key", "admin-key-1")
	w2 := httptest.NewRecorder()
	c.ServeHTTP(w2, r2)
	if w2.Code != 500 {
		t.Errorf("未知目录条目应 500（console 错误语义），得到 %d", w2.Code)
	}
	// 未注入 → 501
	c2, _ := depsFor(t)
	r3 := httptest.NewRequest("POST", "/api/catalog/x/deploy", strings.NewReader(`{}`))
	r3.Header.Set("X-API-Key", "admin-key-1")
	w3 := httptest.NewRecorder()
	c2.ServeHTTP(w3, r3)
	if w3.Code != 501 {
		t.Errorf("未注入应 501，得到 %d", w3.Code)
	}
}

// 自动扩缩策略端点：501 未注入 / GET 默认 / POST 保存 / DELETE 删除 / 审计。
func TestDeploymentAutoscaleEndpoints(t *testing.T) {
	c, _ := depsFor(t)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/deployments/qwen-prod/autoscale"},
		{"POST", "/api/deployments/qwen-prod/autoscale"},
		{"DELETE", "/api/deployments/qwen-prod/autoscale"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != 501 {
			t.Errorf("%s %s 未注入应 501，得到 %d", tc.method, tc.path, w.Code)
		}
	}
	var gotName string
	var gotBody string
	c.deps.GetDeploymentAutoscale = func(name string) (any, error) {
		return map[string]any{"deployment": name, "enabled": false, "min_replicas": 1, "max_replicas": 4}, nil
	}
	c.deps.SetDeploymentAutoscale = func(name string, raw []byte) (any, error) {
		gotName, gotBody = name, string(raw)
		return map[string]any{"deployment": name, "enabled": true, "p99_ms": 800}, nil
	}
	c.deps.DeleteDeploymentAutoscale = func(name string) error { return nil }
	do := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := do("GET", "/api/deployments/qwen-prod/autoscale", ""); code != 200 || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("GET autoscale: %d %s", code, body)
	}
	if code, body := do("POST", "/api/deployments/qwen-prod/autoscale", `{"enabled":true,"p99_ms":800}`); code != 200 || gotName != "qwen-prod" || !strings.Contains(gotBody, "800") {
		t.Fatalf("POST autoscale: %d %s name=%q body=%q", code, body, gotName, gotBody)
	}
	if code, _ := do("DELETE", "/api/deployments/qwen-prod/autoscale", ""); code != 200 {
		t.Fatalf("DELETE autoscale 应 200: %d", code)
	}
	// 普通 GET /api/deployments/<name> 不应被 autoscale 分支吞掉（未注入 ListDeployments → 501）
	if code, _ := do("GET", "/api/deployments/qwen-prod", ""); code != 501 {
		t.Errorf("GET 单个部署未注入应 501，得到 %d", code)
	}
	list, _ := c.AuditList(20)
	found := false
	for _, e := range list {
		if e.Op == "deployments.autoscale.set" {
			found = true
		}
	}
	if !found {
		t.Errorf("autoscale.set 应入审计: %+v", list)
	}
}
