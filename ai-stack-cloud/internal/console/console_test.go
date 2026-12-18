package console

import (
	"database/sql"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-stack-cloud/internal/store"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	s, err := store.Open(t.TempDir() + "/cloud.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s.DB
}

func depsFor(t *testing.T) (*Console, *[]string) {
	t.Helper()
	db := testDB(t)
	audit := &[]string{}
	d := Deps{
		Keys: []string{"admin-key-1"},
		ListNodes: func(labels map[string]string) (any, error) {
			return []map[string]any{{"id": "node-a", "status": "online"}}, nil
		},
		SetLabels: func(id string, labels map[string]string) error {
			*audit = append(*audit, "labels:"+id)
			return nil
		},
		ListModels: func() (any, error) { return []string{"m@v1"}, nil },
		ImportModel: func(raw []byte) (any, error) {
			*audit = append(*audit, "import:"+string(raw))
			return map[string]any{"ok": true}, nil
		},
		DeleteModel: func(name, version string) error {
			*audit = append(*audit, "delete:"+name+"@"+version)
			return nil
		},
		ListJobs: func() (any, error) { return []string{"job-1"}, nil },
		SubmitJob: func(raw []byte) (any, error) {
			return map[string]any{"id": "job-new"}, nil
		},
		GetJob:  func(id string) (any, error) { return map[string]any{"id": id}, nil },
		JobLogs: func(id, token string, tail int) (string, error) { return "log line", nil },
		UsageByProject: func(project string) (any, error) {
			return map[string]int64{"requests": 42}, nil
		},
		UsageByKey: func(key string) (any, error) { return map[string]int64{"requests": 7}, nil },
	}
	c, err := New(db, d)
	if err != nil {
		t.Fatal(err)
	}
	return c, audit
}

// 鉴权：无 Key / 错 Key 401；对 Key 放行。
func TestAuth(t *testing.T) {
	c, _ := depsFor(t)
	req := func(key string) int {
		r := httptest.NewRequest("GET", "/api/nodes", nil)
		if key != "" {
			r.Header.Set("X-API-Key", key)
		}
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		return w.Code
	}
	if req("") != 401 || req("bad") != 401 {
		t.Error("无/错 Key 应 401")
	}
	if req("admin-key-1") != 200 {
		t.Error("管理 Key 应 200")
	}
}

// 四视图 GET 全通。
func TestFourViews(t *testing.T) {
	c, _ := depsFor(t)
	for _, path := range []string{"/api/nodes", "/api/models", "/api/jobs", "/api/usage/project?project=p", "/api/audit"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-API-Key", "admin-key-1")
		w := httptest.NewRecorder()
		c.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Errorf("%s 应 200: %d", path, w.Code)
		}
	}
}

// 写操作走 API 并留审计（谁在何时做了什么）。
func TestMutationsAudited(t *testing.T) {
	c, auditCalls := depsFor(t)
	// 改标签
	r := httptest.NewRequest("POST", "/api/nodes/node-a/labels", strings.NewReader(`{"pool":"infer"}`))
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("改标签应 200: %d %s", w.Code, w.Body.String())
	}
	// 导入模型
	r2 := httptest.NewRequest("POST", "/api/models", strings.NewReader(`{"name":"m","version":"v1"}`))
	r2.Header.Set("X-API-Key", "admin-key-1")
	w2 := httptest.NewRecorder()
	c.ServeHTTP(w2, r2)
	if w2.Code != 200 {
		t.Fatalf("导入模型应 200: %d", w2.Code)
	}
	// 审计记录
	list, err := c.AuditList(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) < 2 {
		t.Fatalf("应至少 2 条审计: %d", len(list))
	}
	// 每条含 key 名、操作、时间
	for _, e := range list {
		if e.Key != "admin-key-1" || e.TS == "" || e.Op == "" {
			t.Errorf("审计记录不完整: %+v", e)
		}
	}
	found := false
	for _, e := range list {
		if e.Op == "nodes.set_labels" && strings.Contains(e.Detail, "node-a") {
			found = true
		}
	}
	if !found {
		t.Errorf("应含 nodes.set_labels 审计: %+v", list)
	}
	_ = auditCalls
}

// GET 不产生审计（只读）。
func TestGetNoAudit(t *testing.T) {
	c, _ := depsFor(t)
	r := httptest.NewRequest("GET", "/api/nodes", nil)
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	list, _ := c.AuditList(10)
	if len(list) != 0 {
		t.Errorf("GET 不应产生审计: %+v", list)
	}
}

// 删除模型审计含模型名。
func TestDeleteAudited(t *testing.T) {
	c, auditCalls := depsFor(t)
	r := httptest.NewRequest("DELETE", "/api/models/m/v1", nil)
	r.Header.Set("X-API-Key", "admin-key-1")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("删除应 200: %d", w.Code)
	}
	list, _ := c.AuditList(10)
	if len(list) != 1 || !strings.Contains(list[0].Detail, "m/v1") {
		t.Errorf("删除审计应含模型名: %+v", list)
	}
	_ = auditCalls
}

// 控制台页面四视图入口。
func TestConsolePage(t *testing.T) {
	c, _ := depsFor(t)
	r := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	body := w.Body.String()
	for _, want := range []string{"节点", "模型", "任务", "用量", "审计"} {
		if !strings.Contains(body, want) {
			t.Errorf("控制台缺少视图: %s", want)
		}
	}
}
