package insight

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// insight_test.go：F-B-02 验收——主题聚类（规则法）+ 反馈标签聚合。

func newAnalyzer(t *testing.T) (*Analyzer, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "insight.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE usage (
		id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
		api_key_id TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
		prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL,
		cached_tokens INTEGER NOT NULL DEFAULT 0, requests INTEGER NOT NULL DEFAULT 1,
		error_code TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	a, err := New(db)
	if err != nil {
		t.Fatal(err)
	}
	a.NowFn = func() time.Time { return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC) }
	return a, db
}

// 主题聚类：med-/qa-/未知路由归桶正确；成本回调生效。
func TestTopicsClassification(t *testing.T) {
	a, db := newAnalyzer(t)
	ins := func(route string, reqs int, ec string) {
		for i := 0; i < reqs; i++ {
			if _, err := db.Exec(`INSERT INTO usage (ts,route,model,api_key_id,project,prompt_tokens,completion_tokens,cached_tokens,requests,error_code)
				VALUES ('2026-12-19T10:00:00Z',?,'m','k','p',100,50,0,1,?)`, route, ec); err != nil {
				t.Fatal(err)
			}
		}
	}
	ins("med-lora", 100, "")
	ins("med-qwen", 50, "HTTP500")
	ins("qa-main", 30, "")
	ins("custom-x", 20, "")
	a.CostOf = func(route string, prompt, cached, comp int64) float64 {
		return float64(prompt+comp) / 1e6 // 简化单价 1 USD/1M
	}
	topics, err := a.Topics(24)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]Topic{}
	for _, tp := range topics {
		byKey[tp.Key] = tp
	}
	med, ok := byKey["med"]
	if !ok || med.Requests != 150 || med.Label != "医疗问答/文书" {
		t.Fatalf("med 桶错: %+v %+v", med, ok)
	}
	// 错误率 = 50/150
	if med.ErrorPct < 33.3 || med.ErrorPct > 33.4 {
		t.Fatalf("med 错误率应 33.3%%: %v", med.ErrorPct)
	}
	// 成本 = (100+50)×150/1e6 = 0.0225
	if med.CostUSD < 0.0224 || med.CostUSD > 0.0226 {
		t.Fatalf("med 成本应 0.0225: %v", med.CostUSD)
	}
	if qa, ok2 := byKey["qa"]; !ok2 || qa.Requests != 30 {
		t.Fatalf("qa 桶错: %+v", byKey["qa"])
	}
	if o, ok3 := byKey["other"]; !ok3 || o.Requests != 20 {
		t.Fatalf("other 桶错: %+v", byKey["other"])
	}
}

// 反馈标签：up/down 落库 + 按桶聚合；非法 label 拒绝。
func TestFeedback(t *testing.T) {
	a, db := newAnalyzer(t)
	ins := func(route string, reqs int) {
		for i := 0; i < reqs; i++ {
			if _, err := db.Exec(`INSERT INTO usage (ts,route,model,api_key_id,project,prompt_tokens,completion_tokens,cached_tokens,requests,error_code)
				VALUES ('2026-12-19T10:00:00Z',?,'m','k','p',100,50,0,1,'')`, route); err != nil {
				t.Fatal(err)
			}
		}
	}
	ins("med-lora", 10)
	if _, err := a.AddFeedback("med-lora", "up", "回答准确", "k1", "trace-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddFeedback("med-lora", "up", "", "k1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddFeedback("med-lora", "down", "慢", "k2", "trace-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddFeedback("med-lora", "excellent", "", "", ""); err == nil {
		t.Fatal("非法 label 应拒绝")
	}
	topics, err := a.Topics(24)
	if err != nil {
		t.Fatal(err)
	}
	if len(topics) == 0 || topics[0].Feedback != 2 || topics[0].FeedbackDn != 1 {
		t.Fatalf("反馈聚合错: %+v", topics)
	}
	fl, err := a.ListFeedback(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(fl) != 3 {
		t.Fatalf("反馈明细应 3 条: %d", len(fl))
	}
	if !strings.Contains(fl[0].Comment, "慢") {
		t.Fatalf("明细倒序错: %+v", fl[0])
	}
}
