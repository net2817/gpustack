package main

// usagecost.go：用量成本聚合（usage 表 × 计费价格表；口径与 billing.Charge 一致）。

import (
	"database/sql"
	"time"

	"ai-stack-cloud/internal/billing"
)

// usageCostRow 成本聚合行（按 route + 上游 model）。
type usageCostRow struct {
	Route            string  `json:"route"`
	Model            string  `json:"model"`
	Requests         int64   `json:"requests"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	Priced           bool    `json:"priced"` // 是否命中价格表（未配价 → cost 0）
}

// usageCostRows 按 (route, model) 聚合用量并套价格表算成本；hours<=0 = 全部时间。
// 计价口径与 billing.Charge 一致：prompt×price_in + cached×price_cached + completion×price_out，×multiplier。
// 价格按路由名（route）查（计费按路由名），未命中再按上游模型名（model）查。
func usageCostRows(db *sql.DB, bs *billing.Store, hours int) ([]usageCostRow, error) {
	q := `SELECT route, model, COALESCE(SUM(requests),0), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(SUM(cached_tokens),0)
		FROM usage`
	var args []any
	if hours > 0 {
		q += ` WHERE ts >= ?`
		args = append(args, time.Now().UTC().Add(-time.Duration(hours)*time.Hour).Format(time.RFC3339))
	}
	q += ` GROUP BY route, model ORDER BY COALESCE(SUM(requests),0) DESC, route, model`
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prices := map[string]*billing.ModelPrice{}
	if bs != nil {
		if ps, err := bs.ListPrices(); err == nil {
			for _, p := range ps {
				if p != nil {
					prices[p.Model] = p
				}
			}
		}
	}
	out := []usageCostRow{}
	for rows.Next() {
		var r usageCostRow
		if err := rows.Scan(&r.Route, &r.Model, &r.Requests, &r.PromptTokens, &r.CompletionTokens, &r.CachedTokens); err != nil {
			return nil, err
		}
		p, ok := prices[r.Route]
		if !ok {
			p, ok = prices[r.Model]
		}
		if ok && p != nil {
			pc := p.PriceCached
			if pc == 0 {
				pc = p.PriceIn
			}
			mul := p.Multiplier
			if mul <= 0 {
				mul = 1
			}
			r.CostUSD = (float64(r.PromptTokens)*p.PriceIn +
				float64(r.CachedTokens)*pc +
				float64(r.CompletionTokens)*p.PriceOut) / 1_000_000 * mul
			r.Priced = true
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
