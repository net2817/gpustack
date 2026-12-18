// Package focus 实现 FOCUS 1.3 列语义成本导出（PRD F-B-03，N2 P1）。
//
// FOCUS（FinOps Open Cost and Usage Specification）1.3（2025-12）核心列：
//   - BillingPeriodStart/End    账期（本月 UTC）
//   - ChargeCategory            费用类别（Usage/Purchase/Tax/Credit；PRIME 全部 Usage）
//   - ChargeDescription         描述（route/model 维度）
//   - BilledCost / ListCost     计费成本 / 目录价成本（折扣明细的差额即 List-Billed）
//   - SkuPriceId                SKU 价格标识（PRIME: model=route → price 表行）
//   - ServiceName               服务名（PRIME Inference / Training）
//   - ResourceName              资源名（route 名）
//   - ContractCommitmentId      合同承诺（1.3 新增；PRIME: 项目 key_quota 契约 id，无=空）
//   - CostAllocation            跨工作负载成本分摊（1.3 新增；PRIME: 项目共享部署按 token 占比分摊）
//
// 数据源：usage 表（requests/tokens）× model_prices（价格）——与 billing.Charge 同口径，
// 但按账期聚合出**报表**（chargeback/showback），不动额度。
//
// 导出形：CSV（财务侧最通用；列名对齐 FOCUS 规范大小写）。
package focus

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Row FOCUS 1.3 导出行（列名即 CSV 表头）。
type Row struct {
	BillingPeriodStart    string  `json:"BillingPeriodStart"`
	BillingPeriodEnd      string  `json:"BillingPeriodEnd"`
	ChargeCategory        string  `json:"ChargeCategory"`
	ChargeDescription     string  `json:"ChargeDescription"`
	ServiceName           string  `json:"ServiceName"`
	ResourceName          string  `json:"ResourceName"`
	SkuPriceId            string  `json:"SkuPriceId"`
	ContractCommitmentId  string  `json:"ContractCommitmentId"`
	PricingQuantity       float64 `json:"PricingQuantity"`       // 计费量（token 数；分摊行=1）
	ListCostUnit          string  `json:"ListCostUnit"`          // 固定 USD
	ListCost              float64 `json:"ListCost"`              // 目录价成本（全按 PriceIn）
	BilledCost            float64 `json:"BilledCost"`            // 实计成本（含 prefix 折扣）
	EffectiveCost         float64 `json:"EffectiveCost"`         // 有效成本（=Billed；分摊前）
	CostAllocationTarget  string  `json:"CostAllocationTarget"`  // 分摊目标项目（共享部署行非空）
	CostAllocationSharePct float64 `json:"CostAllocationSharePct"` // 分摊占比 %
}

// Exporter FOCUS 导出。
type Exporter struct {
	DB *sql.DB
	// CommitmentFor 项目 → 合同承诺标识（可选；无则空列）
	CommitmentFor func(project string) string
	NowFn         func() time.Time
}

// New 创建。
func New(db *sql.DB) *Exporter {
	return &Exporter{DB: db, NowFn: time.Now}
}

// Export 导出指定月份（month 格式 "2026-12"；空=当月）的 FOCUS 1.3 报表。
// 每行 = 项目 × 路由 聚合（tokens/cost 汇总）；含缓存折扣差异（List vs Billed）。
func (e *Exporter) Export(month string) ([]Row, error) {
	if month == "" {
		month = e.NowFn().UTC().Format("2006-01")
	}
	start := month + "-01T00:00:00Z"
	// 下月 1 日
	y, m := 0, 0
	if _, err := fmt.Sscanf(month, "%d-%d", &y, &m); err != nil || m < 1 || m > 12 {
		return nil, fmt.Errorf("月份格式应为 YYYY-MM，收到 %q", month)
	}
	nextY, nextM := y, m+1
	if nextM > 12 {
		nextY, nextM = y+1, 1
	}
	end := fmt.Sprintf("%04d-%02d-01T00:00:00Z", nextY, nextM)

	rows, err := e.DB.Query(`SELECT project, route,
		SUM(requests), SUM(prompt_tokens), SUM(completion_tokens), SUM(cached_tokens)
		FROM usage WHERE ts >= ? AND ts < ? GROUP BY project, route ORDER BY project, route`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 价格表载入（SkuPriceId 与目录价）
	prices := map[string][2]float64{} // model → [PriceIn, PriceCached]
	prows, err := e.DB.Query(`SELECT model, price_in, price_cached FROM model_prices`)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var model string
		var pin, pcached float64
		if err := prows.Scan(&model, &pin, &pcached); err != nil {
			_ = prows.Close()
			return nil, err
		}
		prices[model] = [2]float64{pin, pcached}
	}
	if err := prows.Err(); err != nil {
		return nil, err
	}
	_ = prows.Close()

	var out []Row
	for rows.Next() {
		var project, route string
		var reqs, prompt, completion, cached int64
		if err := rows.Scan(&project, &route, &reqs, &prompt, &completion, &cached); err != nil {
			return nil, err
		}
		pin, pcached := 0.0, 0.0
		if p, ok := prices[route]; ok {
			pin, pcached = p[0], p[1]
		}
		if pcached == 0 {
			pcached = pin
		}
		nonCached := prompt - cached
		if nonCached < 0 {
			nonCached = 0
		}
		list := (float64(prompt)*pin + float64(completion)*pin) / 1e6        // 目录价（无折扣）
		billed := (float64(nonCached)*pin + float64(cached)*pcached + float64(completion)*pin) / 1e6
		r := Row{
			BillingPeriodStart: start, BillingPeriodEnd: end,
			ChargeCategory: "Usage",
			ChargeDescription: fmt.Sprintf("PRIME 推理 %s（%d 请求，%d in / %d cached / %d out tokens）",
				route, reqs, nonCached, cached, completion),
			ServiceName: "PRIME Inference", ResourceName: route,
			SkuPriceId: fmt.Sprintf("prime:model-price:%s", route),
			PricingQuantity: float64(prompt + completion),
			ListCostUnit: "USD", ListCost: list, BilledCost: billed, EffectiveCost: billed,
		}
		if e.CommitmentFor != nil {
			r.ContractCommitmentId = e.CommitmentFor(project)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CSV 表头（FOCUS 1.3 列序）。
var csvHeader = []string{
	"BillingPeriodStart", "BillingPeriodEnd", "ChargeCategory", "ChargeDescription",
	"ServiceName", "ResourceName", "SkuPriceId", "ContractCommitmentId",
	"PricingQuantity", "ListCostUnit", "ListCost", "BilledCost", "EffectiveCost",
	"CostAllocationTarget", "CostAllocationSharePct",
}

// CSV 导出为 CSV 字节（表头 + 数据行；描述含逗号自动引号）。
func (e *Exporter) CSV(month string) ([]byte, []Row, error) {
	rows, err := e.Export(month)
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	b.WriteString(strings.Join(csvHeader, ","))
	b.WriteString("\n")
	for _, r := range rows {
		desc := r.ChargeDescription
		if strings.Contains(desc, ",") || strings.Contains(desc, "\"") {
			desc = "\"" + strings.ReplaceAll(desc, "\"", "\"\"") + "\""
		}
		fmt.Fprintf(&b, "%s,%s,%s,%s,%s,%s,%s,%s,%.0f,%s,%.6f,%.6f,%.6f,%s,%.2f\n",
			r.BillingPeriodStart, r.BillingPeriodEnd, r.ChargeCategory, desc,
			r.ServiceName, r.ResourceName, r.SkuPriceId, r.ContractCommitmentId,
			r.PricingQuantity, r.ListCostUnit, r.ListCost, r.BilledCost, r.EffectiveCost,
			r.CostAllocationTarget, r.CostAllocationSharePct)
	}
	return []byte(b.String()), rows, nil
}
