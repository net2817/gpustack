// Package monitor 实现监控与可观测（PRD F-C11，自研实现）。
//
// 三层指标：
//  1. 基础设施层：GPU 显存、利用率、温度、ECC 错误（agent 推送）
//  2. 引擎层：QPS、P99、TTFT、排队数、KV cache 命中率（网关/引擎上报）
//  3. 请求层：按模型、按 Key 的调用量与错误率（网关计量聚合）
//
// 告警：阈值告警（GPU 温度等）+ 异常检测（滚动基线 z-score）。
// 存储：SQLite 时序表（可插拔；生产可换 ClickHouse，schema 同构）。
package monitor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"
)

// Point 单个指标点。
type Point struct {
	TS     time.Time
	Series string // series 名（如 gpu.temp/hz00-gpu/0、engine.qps/qwen-route）
	Value  float64
	Tags   map[string]string // node/model/key 等维度
}

// Store 时序存储。
type Store struct {
	DB *sql.DB
}

// NewStore 打开并迁移。
func NewStore(db *sql.DB) (*Store, error) {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS metrics (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ts TEXT NOT NULL,
	series TEXT NOT NULL,
	value REAL NOT NULL,
	tags TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_metrics_series_ts ON metrics(series, ts);
CREATE TABLE IF NOT EXISTS alerts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ts TEXT NOT NULL,
	rule TEXT NOT NULL,
	series TEXT NOT NULL,
	value REAL NOT NULL,
	threshold REAL NOT NULL,
	severity TEXT NOT NULL,
	message TEXT NOT NULL,
	resolved INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS alert_rules (
	name TEXT PRIMARY KEY, series TEXT NOT NULL, metric TEXT NOT NULL,
	op TEXT NOT NULL, threshold REAL NOT NULL, severity TEXT NOT NULL
);`); err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

// Ingest 写入一批指标点 + 触发告警评估。
func (s *Store) Ingest(points []Point, rules []Rule) ([]Alert, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	stmt, err := tx.Prepare(`INSERT INTO metrics (ts, series, value, tags) VALUES (?,?,?,?)`)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	for _, p := range points {
		if p.TS.IsZero() {
			p.TS = time.Now()
		}
		tags, _ := json.Marshal(p.Tags)
		if _, err := stmt.Exec(p.TS.UTC().Format(time.RFC3339Nano), p.Series, p.Value, string(tags)); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return nil, err
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.Evaluate(rules, points)
}

// Query 范围查询：某 series 最近 window 内的点（升序）。
func (s *Store) Query(series string, from, to time.Time) ([]Point, error) {
	rows, err := s.DB.Query(`SELECT ts, series, value, tags FROM metrics
		WHERE series=? AND ts>=? AND ts<=? ORDER BY ts`, series,
		from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Point
	for rows.Next() {
		var p Point
		var tsRaw, tagsRaw string
		if err := rows.Scan(&tsRaw, &p.Series, &p.Value, &tagsRaw); err != nil {
			return nil, err
		}
		p.TS, _ = time.Parse(time.RFC3339Nano, tsRaw)
		_ = json.Unmarshal([]byte(tagsRaw), &p.Tags)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListSeries 列出现有 series（面板发现）。
func (s *Store) ListSeries() ([]string, error) {
	rows, err := s.DB.Query(`SELECT DISTINCT series FROM metrics ORDER BY series`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---------- 告警 ----------

// Rule 阈值告警规则。
type Rule struct {
	Name      string  `json:"name"`
	SeriesPfx string  `json:"series"` // series 前缀匹配（如 gpu.temp）
	Op        string  `json:"op"`     // gt / lt
	Threshold float64 `json:"threshold"`
	Severity  string  `json:"severity"` // warning / critical
}

// Alert 告警事件。
type Alert struct {
	TS        string  `json:"ts"`
	Rule      string  `json:"rule"`
	Series    string  `json:"series"`
	Value     float64 `json:"value"`
	Threshold float64 `json:"threshold"`
	Severity  string  `json:"severity"`
	Message   string  `json:"message"`
}

// Evaluate 对新指标点评估规则；触发则落库（同 series+rule 未恢复的告警去重）。
func (s *Store) Evaluate(rules []Rule, points []Point) ([]Alert, error) {
	var fired []Alert
	now := time.Now().UTC().Format(time.RFC3339)
	for _, p := range points {
		for _, r := range rules {
			if !seriesMatch(p.Series, r.SeriesPfx) || !triggered(r.Op, p.Value, r.Threshold) {
				continue
			}
			// 去重：未恢复的同规则同 series 告警已存在则跳过
			var cnt int
			if err := s.DB.QueryRow(`SELECT COUNT(*) FROM alerts WHERE rule=? AND series=? AND resolved=0`,
				r.Name, p.Series).Scan(&cnt); err != nil {
				return fired, err
			}
			if cnt > 0 {
				continue
			}
			a := Alert{
				TS: now, Rule: r.Name, Series: p.Series,
				Value: p.Value, Threshold: r.Threshold, Severity: r.Severity,
				Message: fmt.Sprintf("%s：%s 当前 %.1f（阈值 %s %.1f）", r.Severity, p.Series, p.Value, r.Op, r.Threshold),
			}
			if _, err := s.DB.Exec(`INSERT INTO alerts (ts, rule, series, value, threshold, severity, message)
				VALUES (?,?,?,?,?,?,?)`,
				a.TS, a.Rule, a.Series, a.Value, a.Threshold, a.Severity, a.Message); err != nil {
				return fired, err
			}
			fired = append(fired, a)
		}
	}
	return fired, nil
}

func seriesMatch(series, prefix string) bool {
	return prefix == "" || len(series) >= len(prefix) && series[:len(prefix)] == prefix
}

func triggered(op string, v, threshold float64) bool {
	switch op {
	case "gt":
		return v > threshold
	case "lt":
		return v < threshold
	default:
		return false
	}
}

// ResolveAlert 标记告警恢复（同规则同 series 全部恢复）。
func (s *Store) ResolveAlert(rule, series string) error {
	_, err := s.DB.Exec(`UPDATE alerts SET resolved=1 WHERE rule=? AND series=? AND resolved=0`, rule, series)
	return err
}

// ActiveAlerts 未恢复告警。
func (s *Store) ActiveAlerts() ([]Alert, error) {
	rows, err := s.DB.Query(`SELECT ts, rule, series, value, threshold, severity, message FROM alerts WHERE resolved=0 ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		var a Alert
		if err := rows.Scan(&a.TS, &a.Rule, &a.Series, &a.Value, &a.Threshold, &a.Severity, &a.Message); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---------- 异常检测（滚动基线 z-score）----------

// Anomaly 基于滚动窗口基线的异常判定：|x - mean| > k·std 且 x 显著偏离。
type Anomaly struct {
	Series string  `json:"series"`
	Value  float64 `json:"value"`
	Mean   float64 `json:"mean"`
	Std    float64 `json:"std"`
	ZScore float64 `json:"z_score"`
}

// DetectAnomaly 对 series 最近 window 个点做异常检测（最后一个点是否异常）。
// 窗口 <8 个点时不判定（样本不足）。
func (s *Store) DetectAnomaly(series string, window int, k float64) (*Anomaly, bool, error) {
	if window < 8 {
		window = 8
	}
	to := time.Now().Add(time.Hour) // 取全部历史（量小）
	from := time.Unix(0, 0)
	pts, err := s.Query(series, from, to)
	if err != nil {
		return nil, false, err
	}
	if len(pts) < window {
		return nil, false, nil
	}
	vals := make([]float64, 0, window)
	for _, p := range pts[len(pts)-window-1 : len(pts)-1] { // 基线不含最后一点
		vals = append(vals, p.Value)
	}
	mean := avg(vals)
	std := stdev(vals, mean)
	if std == 0 {
		return &Anomaly{Series: series, Mean: mean, Std: std}, false, nil
	}
	last := pts[len(pts)-1]
	z := (last.Value - mean) / std
	a := &Anomaly{Series: series, Value: last.Value, Mean: mean, Std: std, ZScore: z}
	return a, math.Abs(z) > k, nil
}

func avg(v []float64) float64 {
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

func stdev(v []float64, mean float64) float64 {
	var s float64
	for _, x := range v {
		s += (x - mean) * (x - mean)
	}
	return math.Sqrt(s / float64(len(v)))
}

// ---------- 请求层聚合（按模型/Key 调用量与错误率）----------

// ReqStats 请求层统计。
type ReqStats struct {
	ByModel map[string]*ModelStats `json:"by_model"`
	ByKey   map[string]int64       `json:"by_key"`
}

// ModelStats 单模型统计。
type ModelStats struct {
	Requests int64   `json:"requests"`
	Errors   int64   `json:"errors"`
	ErrorPct float64 `json:"error_pct"`
}

// RequestStats 从 usage 表聚合请求层指标（窗口内）。
func RequestStats(db *sql.DB, from time.Time) (*ReqStats, error) {
	rows, err := db.Query(`SELECT model, api_key_id, error_code, requests FROM usage WHERE ts>=?`,
		from.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stats := &ReqStats{ByModel: map[string]*ModelStats{}, ByKey: map[string]int64{}}
	for rows.Next() {
		var model, keyID, errCode string
		var reqs int64
		if err := rows.Scan(&model, &keyID, &errCode, &reqs); err != nil {
			return nil, err
		}
		ms, ok := stats.ByModel[model]
		if !ok {
			ms = &ModelStats{}
			stats.ByModel[model] = ms
		}
		ms.Requests += reqs
		if errCode != "" {
			ms.Errors += reqs
		}
		stats.ByKey[keyID] += reqs
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, ms := range stats.ByModel {
		if ms.Requests > 0 {
			ms.ErrorPct = float64(ms.Errors) / float64(ms.Requests) * 100
		}
	}
	return stats, nil
}

// TopSeries 按最近值排序取前 N（控制台面板）。
func (s *Store) TopSeries(prefix string, n int) ([]Point, error) {
	series, err := s.ListSeries()
	if err != nil {
		return nil, err
	}
	var out []Point
	for _, se := range series {
		if prefix != "" && !seriesMatch(se, prefix) {
			continue
		}
		pts, err := s.Query(se, time.Unix(0, 0), time.Now().Add(time.Hour))
		if err != nil || len(pts) == 0 {
			continue
		}
		out = append(out, pts[len(pts)-1])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Value > out[j].Value })
	if len(out) > n {
		out = out[:n]
	}
	return out, nil
}
