// Package insight 实现业务分析视图（PRD F-B-02，N2 P1）。
//
// 定位（不自研 NLP，验收原文「先用规则+人工标签」）：
//   - 主题聚类：规则分桶——route 前缀/keywords 匹配（med-→医疗、qa-→问答、
//     summarize-→摘要、embed-→向量化…），未命中归 other；每桶请求/token/成本
//   - 反馈标签：请求方经 X-PIME-Feedback: <label> 头回传（up/down + 备注），
//     落 feedback 表（人工标签面）；按桶聚合满意率
//   - 导出：JSON（控制台业务分析页数据源；CSV 可后续套 focus 的导出形）
package insight

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Topic 主题桶聚合。
type Topic struct {
	Key       string  `json:"key"`         // 桶标识（med/qa/summarize/other…）
	Label     string  `json:"label"`       // 展示名
	Requests  int64   `json:"requests"`    // 窗口内请求
	Tokens    int64   `json:"tokens"`      // prompt+completion
	CostUSD   float64 `json:"cost_usd"`    // 成本（价格回调注入）
	ErrorPct  float64 `json:"error_pct"`
	Feedback  int64   `json:"feedback_up"`  // up 标签数
	FeedbackDn int64  `json:"feedback_down"` // down 标签数

	errs int64 `json:"-"` // 内部聚合（错误请求数）
	nReq int64 `json:"-"` // 内部聚合（总请求）
}

// Feedback 反馈标签（人工面）。
type Feedback struct {
	ID       int64  `json:"id"`
	TS       string `json:"ts"`
	Route    string `json:"route"`
	Label    string `json:"label"`  // up / down
	Comment  string `json:"comment,omitempty"`
	KeyID    string `json:"key_id,omitempty"`
	TraceID  string `json:"trace_id,omitempty"`
}

// Analyzer 业务分析器。
type Analyzer struct {
	DB *sql.DB
	// CostOf 成本回调（billing 口径注入；nil=不计）
	CostOf func(route string, prompt, cached, completion int64) float64
	// Rules 主题规则（route 前缀 → 桶）；nil=默认规则集
	Rules []TopicRule
	NowFn func() time.Time
}

// TopicRule 主题规则。
type TopicRule struct {
	Prefix string // route 前缀匹配
	Key    string // 桶 key
	Label  string
}

// DefaultRules 默认主题规则集（医疗业务路由命名约定）。
func DefaultRules() []TopicRule {
	return []TopicRule{
		{Prefix: "med-", Key: "med", Label: "医疗问答/文书"},
		{Prefix: "qa-", Key: "qa", Label: "通用问答"},
		{Prefix: "summarize-", Key: "summarize", Label: "摘要"},
		{Prefix: "embed-", Key: "embed", Label: "向量化"},
		{Prefix: "lora-", Key: "lora", Label: "LoRA 定制"},
	}
}

// New 创建（建 feedback 表，幂等）。
func New(db *sql.DB) (*Analyzer, error) {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS insight_feedback (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ts TEXT NOT NULL, route TEXT NOT NULL,
	label TEXT NOT NULL, comment TEXT NOT NULL DEFAULT '',
	key_id TEXT NOT NULL DEFAULT '', trace_id TEXT NOT NULL DEFAULT ''
)`);
	err != nil {
		return nil, err
	}
	return &Analyzer{DB: db, Rules: DefaultRules(), NowFn: time.Now}, nil
}

// classify route → 桶 key。
func (a *Analyzer) classify(route string) (key, label string) {
	for _, r := range a.Rules {
		if strings.HasPrefix(route, r.Prefix) {
			return r.Key, r.Label
		}
	}
	return "other", "其他"
}

// AddFeedback 记录反馈标签（label 限 up/down/flag）。
func (a *Analyzer) AddFeedback(route, label, comment, keyID, traceID string) (*Feedback, error) {
	label = strings.ToLower(strings.TrimSpace(label))
	if label != "up" && label != "down" && label != "flag" {
		return nil, fmt.Errorf("label 须 up/down/flag，收到 %q", label)
	}
	f := &Feedback{TS: a.NowFn().UTC().Format(time.RFC3339), Route: route,
		Label: label, Comment: comment, KeyID: keyID, TraceID: traceID}
	res, err := a.DB.Exec(`INSERT INTO insight_feedback (ts,route,label,comment,key_id,trace_id)
		VALUES (?,?,?,?,?,?)`, f.TS, f.Route, f.Label, f.Comment, f.KeyID, f.TraceID)
	if err != nil {
		return nil, err
	}
	f.ID, _ = res.LastInsertId()
	return f, nil
}

// Topics 主题聚合（窗口小时；0=全部）。
func (a *Analyzer) Topics(hours int) ([]Topic, error) {
	q := `SELECT route, SUM(requests),
		SUM(prompt_tokens + completion_tokens),
		SUM(CASE WHEN error_code!='' THEN requests ELSE 0 END),
		SUM(prompt_tokens), SUM(cached_tokens), SUM(completion_tokens)
		FROM usage`
	var args []any
	if hours > 0 {
		q += ` WHERE ts >= ?`
		args = append(args, a.NowFn().UTC().Add(-time.Duration(hours)*time.Hour).Format(time.RFC3339))
	}
	q += ` GROUP BY route`
	rows, err := a.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byKey := map[string]*Topic{}
	order := []string{}
	for rows.Next() {
		var route string
		var reqs, errs, tokens, prompt, cached, comp int64
		if err := rows.Scan(&route, &reqs, &tokens, &errs, &prompt, &cached, &comp); err != nil {
			return nil, err
		}
		key, label := a.classify(route)
		t, ok := byKey[key]
		if !ok {
			t = &Topic{Key: key, Label: label}
			byKey[key] = t
			order = append(order, key)
		}
		t.Requests += reqs
		t.Tokens += tokens
		t.ErrorPct = 0 // 重算
		if a.CostOf != nil {
			t.CostUSD += a.CostOf(route, prompt, cached, comp)
		}
		t.errs += errs // 内部计数（私有字段方案见下）
		t.nReq += reqs
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 错误率按桶重算（聚合后除回总量）
	out := make([]Topic, 0, len(order))
	for _, key := range order {
		t := byKey[key]
		if t.nReq > 0 {
			t.ErrorPct = float64(t.errs) / float64(t.nReq) * 100
		}
		out = append(out, *t)
	}
	// 反馈聚合（feedbackCounts 直接按桶 key 输出）
	fb, err := a.feedbackCountsByTopic(hours)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if counts, ok := fb[out[i].Key]; ok {
			out[i].Feedback = counts.up
			out[i].FeedbackDn = counts.down
		}
	}
	return out, nil
}

// feedbackCountsByTopic 桶 key → up/down 计数。
func (a *Analyzer) feedbackCountsByTopic(hours int) (map[string]struct{ up, down int64 }, error) {
	q := `SELECT route,
		SUM(CASE WHEN label='up' THEN 1 ELSE 0 END),
		SUM(CASE WHEN label='down' THEN 1 ELSE 0 END)
		FROM insight_feedback`
	var args []any
	if hours > 0 {
		q += ` WHERE ts >= ?`
		args = append(args, a.NowFn().UTC().Add(-time.Duration(hours)*time.Hour).Format(time.RFC3339))
	}
	q += ` GROUP BY route`
	rows, err := a.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{ up, down int64 }{}
	for rows.Next() {
		var route string
		var up, down int64
		if err := rows.Scan(&route, &up, &down); err != nil {
			return nil, err
		}
		key, _ := a.classify(route)
		c := out[key]
		c.up += up
		c.down += down
		out[key] = c
	}
	return out, rows.Err()
}

// ListFeedback 反馈明细（最近 N 条）。
func (a *Analyzer) ListFeedback(limit int) ([]Feedback, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := a.DB.Query(`SELECT id, ts, route, label, comment, key_id, trace_id
		FROM insight_feedback ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Feedback
	for rows.Next() {
		var f Feedback
		if err := rows.Scan(&f.ID, &f.TS, &f.Route, &f.Label, &f.Comment, &f.KeyID, &f.TraceID); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
