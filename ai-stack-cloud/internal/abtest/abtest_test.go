package abtest

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// abtest_test.go：F-B-05 验收——两臂流量稳定分发（复用灰度层真机已验）+ 三列报告。

func newStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "ab.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 建实验：校验、同路由唯一 running、自臂拒绝。
func TestCreateValidations(t *testing.T) {
	s := newStore(t)
	e, err := s.Create("r1", "m-a", "m-b", 20)
	if err != nil {
		t.Fatal(err)
	}
	if e.Status != "running" || e.WeightB != 20 {
		t.Fatalf("实验字段错: %+v", e)
	}
	if _, err := s.Create("r1", "m-a", "m-c", 20); err == nil || !strings.Contains(err.Error(), "已有进行中") {
		t.Fatalf("同路由第二个 running 应拒绝: %v", err)
	}
	if _, err := s.Create("r2", "m-x", "m-x", 20); err == nil {
		t.Fatal("自臂应拒绝")
	}
	if _, err := s.Create("r2", "m-x", "m-y", 0); err == nil {
		t.Fatal("weight 0 应拒绝（0/100 是发布）")
	}
	if _, err := s.Create("r2", "m-x", "m-y", 100); err == nil {
		t.Fatal("weight 100 应拒绝")
	}
	// Finish 后可再建
	if err := s.Finish(e.ID, "finished"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("r1", "m-a", "m-c", 30); err != nil {
		t.Fatalf("Finish 后应可再建: %v", err)
	}
}

// Collect：usage 按 model 分桶 + 错误率 + 成本回调；traces 延迟分桶。
func TestCollectArms(t *testing.T) {
	db := newStore(t).DB
	// usage 表
	if _, err := db.Exec(`CREATE TABLE usage (
		id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
		api_key_id TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
		prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL,
		cached_tokens INTEGER NOT NULL DEFAULT 0, requests INTEGER NOT NULL DEFAULT 1,
		error_code TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE request_traces (
		trace_id TEXT, ts TEXT, route TEXT, model TEXT, key_id TEXT, project TEXT,
		status INTEGER, stream INTEGER, ttft_ms REAL, prefill_ms REAL, decode_ms REAL,
		total_ms REAL, prompt_tokens INTEGER, completion_tokens INTEGER, cached_tokens INTEGER,
		estimated INTEGER, err_code TEXT, session_id TEXT, turn INTEGER)`); err != nil {
		t.Fatal(err)
	}
	// usage 表每请求一行（gateway meter.Record 语义）；errs 条 error_code 非空
	insU := func(model string, total, errs int, prompt, comp int64) {
		for i := 0; i < total; i++ {
			ec := ""
			if i < errs {
				ec = "HTTP500"
			}
			if _, err := db.Exec(`INSERT INTO usage (ts,route,model,api_key_id,project,prompt_tokens,completion_tokens,cached_tokens,requests,error_code)
				VALUES ('2026-12-19T01:00:00Z','r1',?,'k','p',?,?,0,1,?)`, model, prompt, comp, ec); err != nil {
				t.Fatal(err)
			}
		}
	}
	insU("m-a", 100, 1, 10, 5)   // 100 请求 1 错（每请求 10/5 tokens → 总 1000/500）
	insU("m-b", 100, 0, 8, 5)    // 100 请求 0 错（总 800/500）
	insT := func(model string, ms float64) {
		if _, err := db.Exec(`INSERT INTO request_traces (trace_id,ts,route,model,status,total_ms)
			VALUES ('t','2026-12-19T01:00:00Z','r1',?,200,?)`, model, ms); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 100; i++ {
		insT("m-a", 500)
		insT("m-b", 300)
	}
	s := newStore(t)
	s.DB = db
	e, _ := s.Create("r1", "m-a", "m-b", 20)
	a, b, err := s.Collect(e, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), func(model string, prompt, cached, comp int64) float64 {
		if model == "m-a" {
			return float64(prompt+comp) / 1e6 * 1.0
		}
		return float64(prompt+comp) / 1e6 * 0.5
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.Requests != 100 || b.Requests != 100 {
		t.Fatalf("分桶错: %+v %+v", a, b)
	}
	if a.ErrorPct != 1.0 || b.ErrorPct != 0 {
		t.Fatalf("错误率错: %v/%v", a.ErrorPct, b.ErrorPct)
	}
	if a.CostUSD != 0.0015 || b.CostUSD != 0.00065 {
		t.Fatalf("成本回调错: %v/%v", a.CostUSD, b.CostUSD)
	}
	if a.AvgMs != 500 || b.AvgMs != 300 {
		t.Fatalf("均延错: %v/%v", a.AvgMs, b.AvgMs)
	}
	if a.P99Ms != 500 || b.P99Ms != 300 {
		t.Fatalf("P99 错: %v/%v", a.P99Ms, b.P99Ms)
	}
}

// 报告判定：样本不足 → insufficient；质量差 ≥5 点 → 质量胜；成本延迟双优 → b_wins；tie。
func TestReportVerdicts(t *testing.T) {
	e := &Experiment{Route: "r1", ArmA: "a", ArmB: "b"}
	// 样本不足
	r := BuildReport(e, ArmMetrics{Arm: "A", Requests: 10}, ArmMetrics{Arm: "B", Requests: 10}, 100, nil)
	if r.Verdict != "insufficient" {
		t.Fatalf("样本不足应 insufficient: %s", r.Verdict)
	}
	// 质量胜
	r2 := BuildReport(e,
		ArmMetrics{Arm: "A", Requests: 500, PassRate: 60, ErrorPct: 1, CostUSD: 1, AvgMs: 500},
		ArmMetrics{Arm: "B", Requests: 500, PassRate: 70, ErrorPct: 1, CostUSD: 1, AvgMs: 500}, 100, nil)
	if r2.Verdict != "b_wins" || !strings.Contains(r2.Reason, "质量") {
		t.Fatalf("质量胜判定错: %s %s", r2.Verdict, r2.Reason)
	}
	// B 质量劣 → a_wins
	r3 := BuildReport(e,
		ArmMetrics{Arm: "A", Requests: 500, PassRate: 70, ErrorPct: 1, CostUSD: 1, AvgMs: 500},
		ArmMetrics{Arm: "B", Requests: 500, PassRate: 60, ErrorPct: 1, CostUSD: 1, AvgMs: 500}, 100, nil)
	if r3.Verdict != "a_wins" {
		t.Fatalf("B 质量劣应 a_wins: %s", r3.Verdict)
	}
	// 成本延迟双优（无质量臂 PassRate=-1）→ b_wins
	r4 := BuildReport(e,
		ArmMetrics{Arm: "A", Requests: 500, PassRate: -1, ErrorPct: 1, CostUSD: 1.0, AvgMs: 500},
		ArmMetrics{Arm: "B", Requests: 500, PassRate: -1, ErrorPct: 1, CostUSD: 0.7, AvgMs: 300}, 100, nil)
	if r4.Verdict != "b_wins" {
		t.Fatalf("双优应 b_wins: %s %s", r4.Verdict, r4.Reason)
	}
	// 无显著差 → tie
	r5 := BuildReport(e,
		ArmMetrics{Arm: "A", Requests: 500, PassRate: -1, ErrorPct: 1, CostUSD: 1.0, AvgMs: 500},
		ArmMetrics{Arm: "B", Requests: 500, PassRate: -1, ErrorPct: 1, CostUSD: 0.95, AvgMs: 480}, 100, nil)
	if r5.Verdict != "tie" {
		t.Fatalf("无显著差应 tie: %s", r5.Verdict)
	}
	// B 错误率翻倍且 >5% → a_wins
	r6 := BuildReport(e,
		ArmMetrics{Arm: "A", Requests: 500, PassRate: -1, ErrorPct: 1, CostUSD: 1.0, AvgMs: 500},
		ArmMetrics{Arm: "B", Requests: 500, PassRate: -1, ErrorPct: 6, CostUSD: 0.7, AvgMs: 300}, 100, nil)
	if r6.Verdict != "a_wins" {
		t.Fatalf("B 错误率劣化应 a_wins: %s", r6.Verdict)
	}
}

// List 倒序。
func TestList(t *testing.T) {
	s := newStore(t)
	e1, _ := s.Create("r1", "a1", "b1", 20)
	_ = s.Finish(e1.ID, "finished")
	e2, _ := s.Create("r1", "a2", "b2", 30)
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != e2.ID {
		t.Fatalf("List 倒序错: %+v", list)
	}
}
