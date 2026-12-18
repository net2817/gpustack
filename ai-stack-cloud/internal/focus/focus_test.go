package focus

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// focus_test.go：F-B-03 验收——FOCUS 1.3 列语义导出（财务可确认的报表）。

func newDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "focus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, ddl := range []string{
		`CREATE TABLE usage (
			id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
			api_key_id TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
			prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL,
			cached_tokens INTEGER NOT NULL DEFAULT 0, requests INTEGER NOT NULL DEFAULT 1,
			error_code TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE model_prices (model TEXT PRIMARY KEY, price_in REAL, price_cached REAL, price_out REAL, multiplier REAL, updated_at TEXT)`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// 导出行：FOCUS 核心列齐、成本与 billing 同口径（List-Billed = prefix 折扣）。
func TestExportRowsAndCosts(t *testing.T) {
	db := newDB(t)
	ins := func(ts, project, route string, prompt, cached, completion int64) {
		// 列序：ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests
		if _, err := db.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests)
			VALUES (?,?,?,?,?,?,?,?,1)`, ts, route, "m", "k", project, prompt, completion, cached); err != nil {
			t.Fatal(err)
		}
	}
	// 价格：in=1.0 / cached=0.25 / out=2.0
	if _, err := db.Exec(`INSERT INTO model_prices (model, price_in, price_cached, price_out, multiplier, updated_at) VALUES ('kv-route', 1.0, 0.25, 2.0, 1.0, '2026-12-01')`); err != nil {
		t.Fatal(err)
	}
	// 12 月账期：1M prompt（0.5M cached）+ 1M out
	ins("2026-12-05T10:00:00Z", "hospital-a", "kv-route", 1_000_000, 500_000, 1_000_000)
	ins("2026-12-06T10:00:00Z", "hospital-a", "kv-route", 1_000_000, 500_000, 1_000_000)

	e := New(db)
	e.NowFn = func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }
	rows, err := e.Export("2026-12")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("应 1 行（project×route 聚合）: %d", len(rows))
	}
	r := rows[0]
	if r.ChargeCategory != "Usage" || r.ServiceName != "PRIME Inference" || r.ResourceName != "kv-route" {
		t.Fatalf("FOCUS 列错: %+v", r)
	}
	if r.SkuPriceId != "prime:model-price:kv-route" {
		t.Fatalf("SkuPriceId 错: %s", r.SkuPriceId)
	}
	// List = (2M in + 2M out)×1.0 = 4.0；Billed = (1M nonCached×1.0 + 1M cached×0.25 + 2M out×1.0) = 3.25
	if r.ListCost < 3.99 || r.ListCost > 4.01 {
		t.Fatalf("ListCost 应 4.0: %v", r.ListCost)
	}
	if r.BilledCost < 3.24 || r.BilledCost > 3.26 {
		t.Fatalf("BilledCost 应 3.25: %v", r.BilledCost)
	}
	// 合同承诺列（CommitmentFor 注入）
	e.CommitmentFor = func(project string) string { return "contract-" + project }
	rows2, _ := e.Export("2026-12")
	if rows2[0].ContractCommitmentId != "contract-hospital-a" {
		t.Fatalf("ContractCommitmentId 应注入: %s", rows2[0].ContractCommitmentId)
	}
}

// CSV：表头对齐 FOCUS 列序、描述含逗号自动引号、1.3 新增列在位。
func TestCSVShape(t *testing.T) {
	db := newDB(t)
	if _, err := db.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests)
		VALUES ('2026-12-05T10:00:00Z', 'r,1', 'm', 'k', 'p', 100, 50, 20, 3)`); err != nil {
		t.Fatal(err)
	}
	e := New(db)
	e.NowFn = func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }
	csv, rows, err := e.CSV("2026-12")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(csv)), "\n")
	if len(lines) != 2 {
		t.Fatalf("CSV 应表头+1 行: %d", len(lines))
	}
	for _, col := range []string{"ContractCommitmentId", "CostAllocationTarget", "BillingPeriodStart", "SkuPriceId"} {
		if !strings.Contains(lines[0], col) {
			t.Fatalf("FOCUS 1.3 列缺失 %s: %s", col, lines[0])
		}
	}
	// 含逗号描述被引号包裹
	if !strings.Contains(lines[1], `"PRIME 推理 r,1`) {
		t.Fatalf("逗号描述应引号包裹: %s", lines[1])
	}
	if len(rows) != 1 {
		t.Fatal("rows 应同步返回")
	}
}

// 非法月份拒绝。
func TestInvalidMonth(t *testing.T) {
	e := New(newDB(t))
	if _, err := e.Export("bad-month"); err == nil {
		t.Fatal("非法月份应拒绝")
	}
}

// ---- F-B-03 预算告警：项目月度成本 ≥ 预算 → 触发一次（同账期去重）----

func TestBudgetAlert(t *testing.T) {
	db := newDB(t)
	// projects 表 + budget 列
	if _, err := db.Exec(`CREATE TABLE projects (name TEXT PRIMARY KEY, max_gpus INTEGER DEFAULT 0, max_jobs INTEGER DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBudgetSchema(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_prices (model, price_in, price_cached, price_out, multiplier, updated_at) VALUES ('r1', 1.0, 0.25, 2.0, 1.0, 'x')`); err != nil {
		t.Fatal(err)
	}
	// hospital-a 本月花 1.625 USD：nonCached 0.5M×1.0 + cached 0.5M×0.25 + out 0.5M×2.0
	if _, err := db.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests)
		VALUES ('2026-12-05T10:00:00Z', 'r1', 'm', 'k', 'hospital-a', 1000000, 500000, 500000, 1)`); err != nil {
		t.Fatal(err)
	}
	e := New(db)
	e.NowFn = func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }
	// 预算 1.5 USD → 已花 1.625 触顶
	if err := e.SetBudget("hospital-a", 1.5); err != nil {
		t.Fatal(err)
	}
	alerts, err := e.CheckBudgets()
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 {
		t.Fatalf("应 1 条预算告警: %+v", alerts)
	}
	a := alerts[0]
	if a.Project != "hospital-a" || a.SpentUSD < 1.62 || a.SpentUSD > 1.63 {
		t.Fatalf("告警内容错: %+v", a)
	}
	// 同账期第二轮不重复
	alerts2, _ := e.CheckBudgets()
	if len(alerts2) != 0 {
		t.Fatalf("同账期应去重: %+v", alerts2)
	}
	// 下月重置（新账期）
	e.NowFn = func() time.Time { return time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC) }
	alerts3, _ := e.CheckBudgets()
	if len(alerts3) != 0 {
		t.Fatalf("下月无用量不应告警: %+v", alerts3)
	}
}
