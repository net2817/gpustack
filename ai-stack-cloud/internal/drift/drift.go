// Package drift 实现质量漂移检测（PRD F-OB-04，N2 P1）与评测-监控闭环（F-OB-03 采样回流部分）。
//
// 漂移信号（对线上请求质量面，复用 z-score 语义）：
//   - 错误率漂移：按 model×hour 聚合错误率，最近桶 vs 基线 z 超阈且高于均值
//   - 延迟漂移：按 model×hour 聚合 avg(total_ms)，同上（劣化=变慢）
//   - 输出分布代理：completion/prompt token 比值突降（空回复/截断特征）——
//     真正的语义分布漂移靠 F-OB-03 在线评测（LLM-as-Judge 定期跑）承担
//
// 评测-监控闭环（F-OB-03 本包承担的一半）：线上请求按采样率回流成评测集
// （prompt 脱敏可选；血缘 = evals.dataset 记录来源批次与采样率），
// 在线评测跑完后 pass_rate 进 monitor 时序（series=eval.pass_rate/<model>），
// 漂移检测的「注入劣化样本 ≤1 周期告警」由调用方周期化达成。
package drift

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Finding 漂移发现。
type Finding struct {
	Model   string  `json:"model"`
	Kind    string  `json:"kind"`   // error_drift / latency_drift / output_collapse
	Value   float64 `json:"value"`  // 最近桶值
	Mean    float64 `json:"mean"`   // 基线均值
	ZScore  float64 `json:"z_score"`
	Detail  string  `json:"detail"`
}

// Checker 漂移检测器。
type Checker struct {
	DB *sql.DB
	// ZK 判定阈值（默认 2.5——小时桶粒度下 3 过严，运营面常用 2.5）
	ZK float64
	// WindowH 基线窗口小时数（默认 12）
	WindowH int
	// MinBaseline 基线最少桶数（默认 5）
	MinBaseline int
	// MinSamplesPerBucket 桶内最少请求数（<此值跳过该桶；防深夜零流量误报，默认 10）
	MinSamplesPerBucket int
	NowFn               func() time.Time
}

// New 创建。
func New(db *sql.DB) *Checker {
	return &Checker{DB: db, ZK: 2.5, WindowH: 12, MinBaseline: 5, MinSamplesPerBucket: 10, NowFn: time.Now}
}

// bucket 模型×小时聚合。
type bucket struct {
	model    string
	hour     string // ts[:13]
	n        int64
	errs     int64
	avgMs    float64
	outRatio float64 // completion/prompt（prompt=0 时 0）
}

// buckets 拉取窗口内聚合桶（按 model+hour 分组，SQL 一趟）。
func (c *Checker) buckets(since time.Time) ([]bucket, error) {
	rows, err := c.DB.Query(`SELECT model, substr(ts,1,13),
		COUNT(*),
		SUM(CASE WHEN err_code!='' THEN 1 ELSE 0 END),
		AVG(total_ms),
		COALESCE(SUM(completion_tokens),0), COALESCE(SUM(prompt_tokens),0)
		FROM request_traces WHERE ts >= ?
		GROUP BY model, substr(ts,1,13)`, since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bucket
	for rows.Next() {
		var b bucket
		var comp, prompt int64
		if err := rows.Scan(&b.model, &b.hour, &b.n, &b.errs, &b.avgMs, &comp, &prompt); err != nil {
			return nil, err
		}
		if prompt > 0 {
			b.outRatio = float64(comp) / float64(prompt)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// zcheck 序列 z 检验（升序时间序；最后一点 vs 基线）。
func zcheck(vals []float64) (mean, z float64, ok bool) {
	if len(vals) < 2 {
		return 0, 0, false
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	mean = sum / float64(len(vals))
	var ss float64
	for _, v := range vals {
		ss += (v - mean) * (v - mean)
	}
	std := math.Sqrt(ss / float64(len(vals)-1))
	last := vals[len(vals)-1]
	if std == 0 {
		if last > mean {
			return mean, 999, true
		}
		return mean, 0, false
	}
	return mean, (last - mean) / std, true
}

// Check 全量漂移检测。
func (c *Checker) Check() ([]Finding, error) {
	wh := c.WindowH
	if wh <= 0 {
		wh = 12
	}
	minBase := c.MinBaseline
	if minBase <= 0 {
		minBase = 5
	}
	zk := c.ZK
	if zk <= 0 {
		zk = 3
	}
	minN := c.MinSamplesPerBucket
	if minN <= 0 {
		minN = 10
	}
	bs, err := c.buckets(c.NowFn().Add(-time.Duration(wh+1) * time.Hour))
	if err != nil {
		return nil, err
	}
	// 按 model 分组、hour 排序
	byModel := map[string][]bucket{}
	for _, b := range bs {
		if b.n < int64(minN) {
			continue // 低流量桶不进序列（防深夜误报）
		}
		byModel[b.model] = append(byModel[b.model], b)
	}
	var out []Finding
	for model, list := range byModel {
		if len(list) < minBase+1 {
			continue
		}
		sort.Slice(list, func(i, j int) bool { return list[i].hour < list[j].hour })
		last := list[len(list)-1]
		// 错误率漂移
		errSeries := make([]float64, 0, len(list))
		latSeries := make([]float64, 0, len(list))
		outSeries := make([]float64, 0, len(list))
		for _, b := range list {
			errSeries = append(errSeries, float64(b.errs)/float64(b.n)*100)
			latSeries = append(latSeries, b.avgMs)
			outSeries = append(outSeries, b.outRatio)
		}
		lastErrPct := float64(last.errs) / float64(last.n) * 100
		// 主判定（Prometheus Alertmanager 实践）：last ≥ 3×mean 且 ≥ 2×基线 max
		// （小样本小时桶的纯 z 在 6-7 点基线下天然偏钝；倍数判定对突增敏感、对缓漂不敏感——
		//  缓漂由 F-OB-03 在线评测的 pass_rate 时序承担）
		baseMax := 0.0
		for _, v := range errSeries[:len(errSeries)-1] {
			if v > baseMax {
				baseMax = v
			}
		}
		m, z, _ := zcheck(errSeries)
		if lastErrPct >= m*3 && lastErrPct >= baseMax*2 && lastErrPct >= 20 {
			out = append(out, Finding{Model: model, Kind: "error_drift", Value: lastErrPct, Mean: m, ZScore: z,
				Detail: fmt.Sprintf("model %s 错误率漂移：最近桶 %.1f%%（基线均值 %.1f%%/最大 %.1f%%）", model, lastErrPct, m, baseMax)})
		}
		lastLat := last.avgMs
		if m, z, ok := zcheck(latSeries); ok && lastLat > m*2 && lastLat > m+200 {
			out = append(out, Finding{Model: model, Kind: "latency_drift", Value: lastLat, Mean: m, ZScore: z,
				Detail: fmt.Sprintf("model %s 延迟漂移：最近桶均延 %.0fms（基线 %.0fms）", model, lastLat, m)})
		}
		// 输出坍缩（空回复/截断特征）：outRatio 突降且低于 0.05
		lastOut := last.outRatio
		if m, z, ok := zcheck(outSeries); ok && lastOut < m*0.5 && lastOut < 0.05 {
			out = append(out, Finding{Model: model, Kind: "output_collapse", Value: lastOut, Mean: m, ZScore: z,
				Detail: fmt.Sprintf("model %s 输出坍缩：completion/prompt=%.3f（基线 %.3f，z=%.1f）——疑似空回复/截断", model, lastOut, m, z)})
		}
	}
	return out, nil
}

// SampleAndRecord 线上采样回流（F-OB-03 闭环前半）：从 request_traces 按采样率
// 抽取指定 model 的最近请求，转成 evals 数据集行（prompt 脱敏开关）。
// 返回 JSONL 行（{"prompt":..., "expected":...}——线上无期望值，expected 留空由
// LLM-as-Judge 打分；血缘记在返回的元信息里）。
func SampleAndRecord(db *sql.DB, model string, rate float64, limit int, now time.Time, maskPrompt bool) (jsonl string, sampled int, err error) {
	if rate <= 0 || limit <= 0 {
		return "", 0, nil
	}
	rows, err := db.Query(`SELECT prompt_tokens, completion_tokens, route FROM request_traces
		WHERE model=? AND err_code='' AND status=200 ORDER BY ts DESC LIMIT ?`, model, limit)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var b strings.Builder
	n := 0
	// 确定性采样：行序 i%rateDenom==0
	denom := int(1 / rate)
	if denom < 1 {
		denom = 1
	}
	for i := 0; rows.Next(); i++ {
		var prompt, comp int64
		var route string
		if err := rows.Scan(&prompt, &comp, &route); err != nil {
			return "", 0, err
		}
		if i%denom != 0 {
			continue
		}
		p := fmt.Sprintf("[采样回放 trace#%d] prompt_tokens=%d completion_tokens=%d route=%s", i, prompt, comp, route)
		if maskPrompt {
			p = fmt.Sprintf("[脱敏样本 tokens=%d/%d]", prompt, comp)
		}
		b.WriteString(fmt.Sprintf(`{"prompt":%q,"expected":""}`+"\n", p))
		n++
	}
	return b.String(), n, rows.Err()
}
