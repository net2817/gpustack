// Package abuse 实现异常用量与滥用检测（PRD F-B-04，N2 P1）。
//
// z-score 底座（internal/monitor.DetectAnomaly 语义）扩展到业务面：
//   - 单 Key 用量突增：最近 1h 请求数 vs 该 Key 过去窗口基线的 z-score
//   - 异常模式请求：错误率突增（探测/爆破特征）、深夜时段高频（可选时段规则）
//
// 设计：不引新表——检测输入直接来自 usage 聚合查询；结果接 notify（调用方装配）。
// 检测是拉模式：周期调用 Check（server 侧 ticker），返回的告警列表由调用方推送。
package abuse

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"time"
)

// Finding 单条异常发现。
type Finding struct {
	Kind    string  `json:"kind"`     // usage_spike / error_spike / offhours_burst
	Subject string  `json:"subject"`  // Key 名或项目名
	Value   float64 `json:"value"`    // 当前值
	Mean    float64 `json:"mean"`     // 基线均值
	ZScore  float64 `json:"z_score"`  // 偏离度
	Detail  string  `json:"detail"`
}

// Checker 异常用量检测器。
type Checker struct {
	DB *sql.DB
	// ZK 异常判定阈值（|z| > ZK 判异常；默认 3）
	ZK float64
	// Window 基线窗口（小时；默认 24）
	WindowH int
	// MinBaseline 基线最少样本（小时桶；不足不判，避免冷启动误报；默认 6）
	MinBaseline int
	// OffHours 深夜时段 [startHour, endHour)（本地时区；空=不启用该规则）
	OffHoursStart, OffHoursEnd int
	// OffHoursMinRequests 深夜单 Key 请求阈值（默认 200）
	OffHoursMinRequests int
	NowFn func() time.Time
}

// New 创建（默认参数）。
func New(db *sql.DB) *Checker {
	return &Checker{DB: db, ZK: 3, WindowH: 24, MinBaseline: 6, OffHoursMinRequests: 200, NowFn: time.Now}
}

// Check 全量检测：单 Key 突增 + 错误率突增 + 深夜高频。返回异常列表（无异常 = 空切片）。
func (c *Checker) Check() ([]Finding, error) {
	out := []Finding{}
	spikes, err := c.checkSpikes()
	if err != nil {
		return nil, err
	}
	out = append(out, spikes...)
	off, err := c.checkOffHours()
	if err != nil {
		return nil, err
	}
	out = append(out, off...)
	return out, nil
}

// hourlyRows 按 Key 聚合小时桶（requests / errors）。
func (c *Checker) hourlyRows(since time.Time) (map[string][]float64, map[string][]float64, error) {
	reqs := map[string][]float64{}
	errs := map[string][]float64{}
	rows, err := c.DB.Query(`SELECT api_key_id, requests, error_code, ts
		FROM usage WHERE ts >= ? ORDER BY ts`, since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	// 逐行聚合到小时桶（ts 文本前 13 位 = "2026-12-19T04"）
	bucketReq := map[string]map[string]float64{}
	bucketErr := map[string]map[string]float64{}
	for rows.Next() {
		var key, errCode, ts string
		var requests int64
		if err := rows.Scan(&key, &requests, &errCode, &ts); err != nil {
			return nil, nil, err
		}
		if len(ts) < 13 {
			continue
		}
		b := ts[:13]
		if bucketReq[key] == nil {
			bucketReq[key] = map[string]float64{}
			bucketErr[key] = map[string]float64{}
		}
		bucketReq[key][b] += float64(requests)
		if errCode != "" {
			bucketErr[key][b] += float64(requests)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// 补零桶：基线必须包含无流量的小时（否则夜间基线天然缺失 → 白天突增永远异常）
	// 改为：只对出现过的桶统计（z-score 对零桶敏感度由窗口长度保证）——
	// 但这会让 24 窗里只有 1 个桶的 Key 永不告警（MinBaseline 拦住）。
	for key, bm := range bucketReq {
		// 桶按时间序排列（map 遍历无序——z-score 的"最后一点"必须是真的最近小时）
		buckets := make([]string, 0, len(bm))
		for b := range bm {
			buckets = append(buckets, b)
		}
		sort.Strings(buckets)
		for _, b := range buckets {
			v := bm[b]
			reqs[key] = append(reqs[key], v)
			if bm2 := bucketErr[key]; bm2[b] > 0 {
				errs[key] = append(errs[key], bm2[b]/v*100)
			} else {
				errs[key] = append(errs[key], 0)
			}
		}
	}
	return reqs, errs, nil
}

// zscore 序列均值/标准差 + 最后一点 z。
func zscore(vals []float64) (mean, std, z float64, ok bool) {
	if len(vals) < 2 {
		return 0, 0, 0, false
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
	std = math.Sqrt(ss / float64(len(vals)-1))
	last := vals[len(vals)-1]
	if std == 0 {
		// 全平基线 + 末点跳变：z 按大值处理（无法除零；用固定高 z 让阈值判定通过）
		if last > mean {
			return mean, 0, 999, true
		}
		return mean, 0, 0, false
	}
	z = (last - mean) / std
	return mean, std, z, true
}

// checkSpikes 单 Key 请求量与错误率突增。
func (c *Checker) checkSpikes() ([]Finding, error) {
	now := c.NowFn()
	window := c.WindowH
	if window <= 0 {
		window = 24
	}
	minBase := c.MinBaseline
	if minBase <= 0 {
		minBase = 6
	}
	zk := c.ZK
	if zk <= 0 {
		zk = 3
	}
	reqs, errs, err := c.hourlyRows(now.Add(-time.Duration(window+1) * time.Hour))
	if err != nil {
		return nil, err
	}
	var out []Finding
	for key, series := range reqs {
		if len(series) < minBase+1 {
			continue
		}
		baseline, last := series[:len(series)-1], series[len(series)-1]
		// 请求量突增
		mean, _, z, ok := zscore(append(append([]float64{}, baseline...), last))
		if ok && math.Abs(z) > zk && last > mean {
			out = append(out, Finding{
				Kind: "usage_spike", Subject: key, Value: last, Mean: mean, ZScore: z,
				Detail: fmt.Sprintf("Key %s 最近小时请求 %.0f（基线均值 %.1f，z=%.1f）", key, last, mean, z),
			})
		}
		// 错误率突增（探测/爆破特征：错误率高且量大）
		if es, ok2 := errs[key]; ok2 && len(es) >= minBase+1 {
			eb, el := es[:len(es)-1], es[len(es)-1]
			em, _, ez, eok := zscore(append(append([]float64{}, eb...), el))
			if eok && el >= 50 && math.Abs(ez) > zk && el > em {
				out = append(out, Finding{
					Kind: "error_spike", Subject: key, Value: el, Mean: em, ZScore: ez,
					Detail: fmt.Sprintf("Key %s 最近小时错误率 %.1f%%（基线 %.1f%%，错误数 %.0f）——疑似探测/爆破", key, el, em, last*el/100),
				})
			}
		}
	}
	return out, nil
}

// checkOffHours 深夜时段高频（单 Key 请求超阈值即告警，不走 z-score——深夜基线稀疏）。
func (c *Checker) checkOffHours() ([]Finding, error) {
	if c.OffHoursStart == c.OffHoursEnd {
		return nil, nil // 未启用
	}
	now := c.NowFn()
	h := now.Hour()
	inOff := false
	if c.OffHoursStart < c.OffHoursEnd {
		inOff = h >= c.OffHoursStart && h < c.OffHoursEnd
	} else { // 跨午夜（如 23-6）
		inOff = h >= c.OffHoursStart || h < c.OffHoursEnd
	}
	if !inOff {
		return nil, nil
	}
	minReq := c.OffHoursMinRequests
	if minReq <= 0 {
		minReq = 200
	}
	since := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
	rows, err := c.DB.Query(`SELECT api_key_id, SUM(requests) FROM usage WHERE ts>=? GROUP BY api_key_id HAVING SUM(requests)>=?`,
		since, minReq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		var key string
		var reqs float64
		if err := rows.Scan(&key, &reqs); err != nil {
			return nil, err
		}
		out = append(out, Finding{
			Kind: "offhours_burst", Subject: key, Value: reqs,
			Detail: fmt.Sprintf("Key %s 深夜时段（%02d-%02d 点）1h 内 %.0f 请求，超阈值 %d", key, c.OffHoursStart, c.OffHoursEnd, reqs, minReq),
		})
	}
	return out, rows.Err()
}
