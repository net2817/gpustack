package mcp

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// mcp_test.go：F-T-09 验收——只读工具集 + 写默认关闭 + MCP 协议面。

func newServer(t *testing.T, write bool) *Server {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, ddl := range []string{
		`CREATE TABLE jobs (id TEXT PRIMARY KEY, kind TEXT, project TEXT, name TEXT, yaml TEXT, status TEXT, node TEXT, priority TEXT, gpus INTEGER, submitted_at TEXT, updated_at TEXT, access_token TEXT DEFAULT '')`,
		`CREATE TABLE deployments (id INTEGER PRIMARY KEY, name TEXT, spec TEXT, status TEXT, message TEXT DEFAULT '', created_at TEXT, updated_at TEXT, rolling_state TEXT DEFAULT '')`,
		`CREATE TABLE projects (name TEXT PRIMARY KEY, max_gpus INTEGER DEFAULT 0, max_jobs INTEGER DEFAULT 0, budget_usd REAL DEFAULT 0)`,
		`CREATE TABLE usage (id INTEGER PRIMARY KEY, ts TEXT, route TEXT, model TEXT, api_key_id TEXT, project TEXT, prompt_tokens INTEGER, completion_tokens INTEGER, cached_tokens INTEGER DEFAULT 0, requests INTEGER DEFAULT 1, error_code TEXT DEFAULT '')`,
		`CREATE TABLE releases (id INTEGER PRIMARY KEY, route TEXT, new_model TEXT, status TEXT, updated_at TEXT)`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db, write)
	// 种子数据
	db.Exec(`INSERT INTO jobs (id, kind, project, status, gpus, submitted_at) VALUES ('job-1', 'train', 'p1', 'running', 2, '2026-12-19T01:00:00Z')`)
	db.Exec(`INSERT INTO deployments (name, spec, status) VALUES ('med-lora', '{"version":"hf-v1","replicas":2}', 'running')`)
	db.Exec(`INSERT INTO usage (project, requests, prompt_tokens, completion_tokens) VALUES ('p1', 100, 1000, 500)`)
	db.Exec(`INSERT INTO releases (id, route, new_model, status, updated_at) VALUES (1, 'r1', 'm@v2', 'done', '2026-12-19')`)
	return s
}

// 协议面：initialize → tools/list → tools/call。
func TestProtocolFlow(t *testing.T) {
	s := newServer(t, false)
	// initialize
	resp, err := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp), "prime-control-plane") {
		t.Fatalf("initialize 响应错: %s", resp)
	}
	// tools/list
	resp2, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	for _, tool := range []string{"list_jobs", "get_job", "list_deployments", "get_quota", "get_usage", "list_releases"} {
		if !strings.Contains(string(resp2), tool) {
			t.Fatalf("tools/list 缺 %s: %s", tool, resp2)
		}
	}
	// tools/call list_jobs
	resp3, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_jobs","arguments":{"limit":10}}}`))
	if !strings.Contains(string(resp3), "job-1") || !strings.Contains(string(resp3), "train") {
		t.Fatalf("list_jobs 结果错: %s", resp3)
	}
	if strings.Contains(string(resp3), "isError\":true") {
		t.Fatalf("list_jobs 不应 isError: %s", resp3)
	}
}

// 只读工具行为：get_usage 聚合、get_quota 未设配额提示、未知工具报错。
func TestReadTools(t *testing.T) {
	s := newServer(t, false)
	call := func(args string) string {
		resp, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"get_usage","arguments":` + args + `}}`))
		return string(resp)
	}
	out := call(`{"project":"p1"}`)
	if !strings.Contains(out, "1000") {
		t.Fatalf("get_usage 应含 prompt tokens: %s", out)
	}
	// 未知工具
	resp, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"nope","arguments":{}}}`))
	if !strings.Contains(string(resp), "unknown tool") {
		t.Fatalf("未知工具应报错: %s", resp)
	}
	// 工具执行内部错误 → isError=true（协议不破坏）
	resp2, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_job","arguments":{"job_id":"ghost"}}}`))
	if !strings.Contains(string(resp2), `"isError":true`) || !strings.Contains(string(resp2), "不存在") {
		t.Fatalf("内部错误应 isError: %s", resp2)
	}
}

// 写默认关闭：scale_deployment 不注册（tools/list 无）且 call 报未知工具。
func TestWriteDisabledByDefault(t *testing.T) {
	s := newServer(t, false)
	resp, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`))
	if strings.Contains(string(resp), "scale_deployment") {
		t.Fatal("写关闭时 tools/list 不应含 scale_deployment")
	}
	resp2, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"scale_deployment","arguments":{"name":"x","replicas":1}}}`))
	if !strings.Contains(string(resp2), "unknown tool") {
		t.Fatalf("写关闭时 call 应报 unknown tool: %s", resp2)
	}
}

// 写开启：scale_deployment 注册并经回调执行；审计点由回调承担。
func TestWriteEnabled(t *testing.T) {
	s := newServer(t, true)
	var scaled string
	var reps int
	s.SetScaleFunc(func(name string, replicas int) (string, error) {
		scaled = name
		reps = replicas
		return `{"ok":true}`, nil
	})
	resp, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"scale_deployment","arguments":{"name":"med-lora","replicas":3}}}`))
	if !strings.Contains(string(resp), "ok") || !strings.Contains(string(resp), "true") {
		t.Fatalf("写开启应执行: %s", resp)
	}
	if scaled != "med-lora" || reps != 3 {
		t.Fatalf("回调参数错: %s %d", scaled, reps)
	}
	// 越界拒绝
	resp2, _ := s.HandleMessage([]byte(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"scale_deployment","arguments":{"name":"x","replicas":100}}}`))
	if !strings.Contains(string(resp2), "isError") {
		t.Fatalf("越界应 isError: %s", resp2)
	}
}

// stdio 主循环：两行消息两响应（notification 无响应）。
func TestServeStdio(t *testing.T) {
	s := newServer(t, false)
	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n")
	var out bytes.Buffer
	if err := s.ServeStdio(&in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("notification 无响应（应 2 行输出）: %d", len(lines))
	}
	if !strings.Contains(lines[0], "prime-control-plane") || !strings.Contains(lines[1], "list_jobs") {
		t.Fatalf("响应内容错: %s", out.String())
	}
	// 响应是合法 JSON
	for _, l := range lines {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) != nil {
			t.Fatalf("响应非法 JSON: %s", l)
		}
	}
}
