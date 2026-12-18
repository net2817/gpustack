package orgusage

import (
	"path/filepath"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ou, err := NewStore(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	return ou
}

// Rebuild 从 request_traces 聚合：org/key/route/model 维度 + 日桶 + 错误计数
func TestRebuildFromTraces(t *testing.T) {
	ou := newStore(t)
	// request_traces 表由 trace.NewStore 建——测试内直建同构表（只含聚合用列）
	if _, err := ou.DB.Exec(`CREATE TABLE IF NOT EXISTS request_traces (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		trace_id TEXT NOT NULL UNIQUE, ts TEXT NOT NULL, route TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '', key_id TEXT NOT NULL DEFAULT '', project TEXT NOT NULL DEFAULT '',
		status INTEGER NOT NULL DEFAULT 200, stream INTEGER NOT NULL DEFAULT 0,
		ttft_ms REAL NOT NULL DEFAULT 0, prefill_ms REAL NOT NULL DEFAULT 0,
		decode_ms REAL NOT NULL DEFAULT 0, total_ms REAL NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0, completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0, estimated INTEGER NOT NULL DEFAULT 0,
		err_code TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
		turn INTEGER NOT NULL DEFAULT 0, org TEXT NOT NULL DEFAULT '', user TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatal(err)
	}
	// 造 3 条 trace（2 成功 1 失败，跨 2 天 2 组织）
	traces := []string{
		`INSERT INTO request_traces (trace_id,ts,route,model,key_id,status,prompt_tokens,completion_tokens,cached_tokens,estimated,org,user,project) VALUES ('t1','2026-12-18T01:00:00Z','qwen-fp8','otel','ak-demo',200,100,50,20,1,'org-med','alice','proj-med')`,
		`INSERT INTO request_traces (trace_id,ts,route,model,key_id,status,prompt_tokens,completion_tokens,cached_tokens,estimated,org,user,project) VALUES ('t2','2026-12-18T02:00:00Z','qwen-fp8','otel','ak-demo',200,200,60,0,1,'org-med','alice','proj-med')`,
		`INSERT INTO request_traces (trace_id,ts,route,model,key_id,status,prompt_tokens,completion_tokens,cached_tokens,estimated,org,user,project) VALUES ('t3','2026-12-19T01:00:00Z','qwen','otel2','ak-other',500,10,0,0,0,'org-qa','bob','proj-qa')`,
	}
	for _, q := range traces {
		if _, err := ou.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	n, err := ou.Rebuild()
	if err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Fatalf("应聚合出 ≥2 行（12-18 两成功一行 + 12-19 错误一行），得到 %d", n)
	}
	// 按 organization 维度查
	rows, err := ou.Query(QueryParams{GroupBy: "organization"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("组织维度应 2 行（org-med/org-qa），得到 %d: %+v", len(rows), rows)
	}
	// 排序按请求数降序：org-med（2 请求）在前
	if rows[0].Org != "org-med" || rows[0].Requests != 2 {
		t.Fatalf("第一行应 org-med/2 请求: %+v", rows[0])
	}
	if rows[0].PromptTokens != 300 || rows[0].CompletionTokens != 110 {
		t.Fatalf("token 汇总不对: %+v", rows[0])
	}
	if rows[0].Errors != 0 {
		t.Fatalf("成功行 errors 应 0: %+v", rows[0])
	}
	// 按 user 维度（官方语义：保留日期列）
	rows, err = ou.Query(QueryParams{GroupBy: "date"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("date 维度应 2 行，得到 %d", len(rows))
	}
	// 错误行归因：org-qa 1 请求 1 错误
	rows, err = ou.Query(QueryParams{GroupBy: "organization", Org: "org-qa"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("org-qa 过滤应 1 行: %d %v", len(rows), err)
	}
	if rows[0].Errors != 1 {
		t.Fatalf("org-qa 错误数应 1: %+v", rows[0])
	}
}

// RecordAggregate 增量累计：同维度冲突累加
func TestRecordAggregateIncrement(t *testing.T) {
	ou := newStore(t)
	for i := 0; i < 3; i++ {
		if err := ou.RecordAggregate("org-x", "alice", "proj-a", "ak-1", "route-a", "model-a", "2026-12-18T10:00:00Z", 100, 10, 50, false, 0.5); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := ou.Query(QueryParams{GroupBy: "api_key"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("应 1 行: %d %v", len(rows), err)
	}
	if rows[0].Requests != 3 || rows[0].PromptTokens != 300 || rows[0].EstimatedUSD < 1.4 {
		t.Fatalf("增量累计不对: %+v", rows[0])
	}
	// 不同日分桶
	if err := ou.RecordAggregate("org-x", "alice", "proj-a", "ak-1", "route-a", "model-a", "2026-12-19T10:00:00Z", 100, 0, 50, false, 0.5); err != nil {
		t.Fatal(err)
	}
	rows, _ = ou.Query(QueryParams{GroupBy: "date"})
	if len(rows) != 2 {
		t.Fatalf("跨日应 2 行，得到 %d", len(rows))
	}
}

// 非法 group_by 拒绝（注入面）
func TestQueryInvalidGroupBy(t *testing.T) {
	ou := newStore(t)
	if _, err := ou.Query(QueryParams{GroupBy: "date; DROP TABLE users"}); err == nil {
		t.Fatal("非法 group_by 应拒绝")
	}
}

// 组织成员：添加/角色/最后 owner 保护
func TestOrgMembers(t *testing.T) {
	ou := newStore(t)
	if err := ou.AddOrgMember("med", "alice", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := ou.AddOrgMember("med", "bob", "manager"); err != nil {
		t.Fatal(err)
	}
	if err := ou.AddOrgMember("med", "carol", ""); err != nil {
		t.Fatal(err)
	}
	// 默认 role=member
	ms, err := ou.ListOrgMembers("med")
	if err != nil || len(ms) != 3 {
		t.Fatalf("应 3 成员: %d %v", len(ms), err)
	}
	// 最后 owner 不可移除
	if err := ou.RemoveOrgMember("med", "alice"); err == nil {
		t.Fatal("仅剩 owner 移除应拒绝")
	}
	// 加第二 owner 后可移除
	if err := ou.AddOrgMember("med", "dave", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := ou.RemoveOrgMember("med", "alice"); err != nil {
		t.Fatalf("两名 owner 时移除应成功: %v", err)
	}
	// 非法 role 拒绝
	if err := ou.AddOrgMember("med", "eve", "superadmin"); err == nil {
		t.Fatal("非法 role 应拒绝")
	}
	// 用户多组织
	if err := ou.AddOrgMember("qa", "alice", "member"); err != nil {
		t.Fatal(err)
	}
	// alice 之前被移出 med（owner 保护测试），现属 qa
	orgs, err := ou.OrgsOfUser("alice")
	if err != nil || len(orgs) != 1 || orgs[0] != "qa" {
		t.Fatalf("alice 应属 [qa]: %v %v", orgs, err)
	}
}

// 用户组：建/删/成员计数
func TestGroups(t *testing.T) {
	ou := newStore(t)
	if err := ou.AddGroup("med-eng", "med", "医疗工程组"); err != nil {
		t.Fatal(err)
	}
	if err := ou.AddGroupMember("med-eng", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := ou.AddGroupMember("med-eng", "bob"); err != nil {
		t.Fatal(err)
	}
	gs, err := ou.ListGroups("med")
	if err != nil || len(gs) != 1 {
		t.Fatalf("应 1 组: %d %v", len(gs), err)
	}
	if gs[0].Members != 2 {
		t.Fatalf("成员数应 2（denormalized）: %+v", gs[0])
	}
	// 平台级组不混入 org 过滤
	if err := ou.AddGroup("platform-ops", "", "平台运维"); err != nil {
		t.Fatal(err)
	}
	gs, _ = ou.ListGroups("med")
	if len(gs) != 1 {
		t.Fatalf("org 过滤后应 1 组，得到 %d", len(gs))
	}
	// 删组连带成员
	if err := ou.DeleteGroup("med-eng"); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = ou.DB.QueryRow(`SELECT COUNT(*) FROM group_members WHERE group_name='med-eng'`).Scan(&n)
	if n != 0 {
		t.Fatalf("删组应连带成员关系，残留 %d", n)
	}
}

// 组织预算：设定→月费汇总→触顶 fired 去重→IsOrgExceeded 硬闸门
func TestOrgBudgetAndInvoice(t *testing.T) {
	ou := newStore(t)
	// orgs 表（users.NewStore 建——测试内直建同构）
	if _, err := ou.DB.Exec(`CREATE TABLE IF NOT EXISTS orgs (
		name TEXT PRIMARY KEY, display TEXT NOT NULL DEFAULT '',
		max_gpus INTEGER NOT NULL DEFAULT 0, max_jobs INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ou.DB.Exec(`INSERT INTO orgs (name, created_at) VALUES ('med', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if err := ou.SetOrgBudget("med", 10.0); err != nil {
		t.Fatal(err)
	}
	// 当月费用 8.5（未触顶）
	if err := ou.RecordAggregate("med", "alice", "proj-med", "ak-1", "r", "m", time.Now().UTC().Format("2006-01-02")+"T10:00:00Z", 100, 0, 50, false, 8.5); err != nil {
		t.Fatal(err)
	}
	if exceeded, err := ou.IsOrgExceeded("med"); err != nil || exceeded {
		t.Fatalf("8.5<10 不应触顶: %v %v", exceeded, err)
	}
	fired, err := ou.CheckOrgBudgets()
	if err != nil || len(fired) != 0 {
		t.Fatalf("未触顶 fired 应空: %d %v", len(fired), err)
	}
	// 加到 11 → 触顶
	if err := ou.RecordAggregate("med", "alice", "proj-med", "ak-1", "r", "m", time.Now().UTC().Format("2006-01-02")+"T11:00:00Z", 100, 0, 50, false, 2.5); err != nil {
		t.Fatal(err)
	}
	exceeded, err := ou.IsOrgExceeded("med")
	if err != nil || !exceeded {
		t.Fatalf("11≥10 应触顶: %v %v", exceeded, err)
	}
	fired, err = ou.CheckOrgBudgets()
	if err != nil || len(fired) != 1 {
		t.Fatalf("触顶应报 1 组织: %d %v", len(fired), err)
	}
	if fired[0].MonthUsed < 11 {
		t.Fatalf("月费应 ≥11: %+v", fired[0])
	}
	// 无预算组织不触顶
	exceeded, _ = ou.IsOrgExceeded("no-budget-org")
	if exceeded {
		t.Fatal("无预算组织应 false")
	}
	// 空组织安全
	exceeded, _ = ou.IsOrgExceeded("")
	if exceeded {
		t.Fatal("空 org 应 false")
	}
	// 账单：两行明细+合计
	inv, err := ou.OrgInvoiceLines("med", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Lines) != 1 {
		t.Fatalf("同 route/model 应聚合 1 行: %d", len(inv.Lines))
	}
	if inv.Total < 11 {
		t.Fatalf("账单合计应 ≥11: %v", inv.Total)
	}
	// 历史月账单（快照语义：指定月）
	inv2, err := ou.OrgInvoiceLines("med", "2025-01")
	if err != nil || inv2.Total != 0 {
		t.Fatalf("历史空月账单应 0: %v %v", inv2, err)
	}
}
