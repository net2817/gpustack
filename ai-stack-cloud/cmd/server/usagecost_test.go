package main

import (
	"path/filepath"
	"testing"

	"ai-stack-cloud/internal/billing"
	"ai-stack-cloud/internal/store"
)

// usagecost_test.go：用量成本聚合（usage × 价格表，口径同 billing.Charge）。

func TestUsageCostRows(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "uc.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	bs, err := billing.NewStore(st.DB)
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.SetPrice(billing.ModelPrice{Model: "qwen-route", PriceIn: 0.5, PriceCached: 0.1, PriceOut: 1.0, Multiplier: 1}); err != nil {
		t.Fatal(err)
	}
	// 只配了「上游模型名」的价格（route 名不命中时按 model 名兜底）
	if err := bs.SetPrice(billing.ModelPrice{Model: "model-only", PriceIn: 2.0, PriceOut: 4.0}); err != nil {
		t.Fatal(err)
	}
	ins := func(ts, route, model string, prompt, comp, cached, req int64) {
		if _, err := st.DB.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, cached_tokens, requests, error_code)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, ts, route, model, "k1", "p1", prompt, comp, cached, req, ""); err != nil {
			t.Fatal(err)
		}
	}
	// 已有价格的路由：2 条合计 prompt=1M, cached=0.5M, completion=1M → 0.5 + 0.05 + 1.0 = 1.55 USD
	ins("2026-12-17T10:00:00Z", "qwen-route", "upstream-model", 500_000, 500_000, 250_000, 1)
	ins("2026-12-17T10:01:00Z", "qwen-route", "upstream-model", 500_000, 500_000, 250_000, 1)
	// 未配价的路由 → cost 0，priced=false
	ins("2026-12-17T10:02:00Z", "no-price-route", "up2", 1000, 1000, 0, 1)
	// 价格按上游模型名兜底命中：route 不带价格但 model 名配了价 → 1M prompt × 2.0 = 2.0 USD
	ins("2026-12-17T10:03:00Z", "alias-route", "model-only", 1_000_000, 0, 0, 1)
	// 很早以前的记录（时间窗过滤用）
	ins("2020-01-01T00:00:00Z", "old-route", "m", 1, 1, 0, 1)

	rows, err := usageCostRows(st.DB, bs, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("应 4 行，得到 %d: %+v", len(rows), rows)
	}
	byRoute := map[string]usageCostRow{}
	for _, r := range rows {
		byRoute[r.Route] = r
	}
	q := byRoute["qwen-route"]
	if q.Requests != 2 || q.PromptTokens != 1_000_000 || q.CachedTokens != 500_000 || q.CompletionTokens != 1_000_000 {
		t.Errorf("qwen-route 聚合不对: %+v", q)
	}
	if q.CostUSD < 1.549 || q.CostUSD > 1.551 || !q.Priced {
		t.Errorf("qwen-route 成本应 ≈1.55 且 priced: %+v", q)
	}
	u := byRoute["no-price-route"]
	if u.CostUSD != 0 || u.Priced {
		t.Errorf("no-price-route 应未配价（cost=0, priced=false）: %+v", u)
	}
	a := byRoute["alias-route"]
	if a.CostUSD < 1.99 || a.CostUSD > 2.01 || !a.Priced {
		t.Errorf("alias-route 应按 model 名兜底命中 2.0 USD: %+v", a)
	}
	// 时间窗：hours=24 不含 2020 年的旧记录；hours=0 全量含
	rows, _ = usageCostRows(st.DB, bs, 24)
	for _, r := range rows {
		if r.Route == "old-route" {
			t.Error("24h 窗口应不含 2020 年的记录")
		}
	}
	rows, _ = usageCostRows(st.DB, bs, 0)
	foundOld := false
	for _, r := range rows {
		if r.Route == "old-route" {
			foundOld = true
		}
	}
	if !foundOld {
		t.Error("全量窗口应含 old-route")
	}
}
