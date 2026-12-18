// Package evals 实现模型质量评测（PRD v2.0 D2，对标 GPUStack model_evaluations）。
//
// 形态：数据集（JSONL：prompt + 可选 expected + judge 提示）→ 批量跑推理端点 →
// 双轨打分 → 报告（通过率/得分分布/延迟）落库可查。
//
// 双轨打分：
//  1. 精确/包含匹配（expected 有值时）——确定性，零成本
//  2. LLM-as-Judge（judge_endpoint 配置时）——用强模型按 rubric 1-5 打分+理由
//
// 与平台集成：评测跑在网关上（带业务 Key 走 /v1/chat/completions），
// 计量/trace/限流全链路自动生效——评测本身也是一次「业务流量」的演练。
package evals

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// DatasetStatus 评测任务状态。
const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusFailed  = "failed"
)

// Case 数据集单条。
type Case struct {
	Prompt   string `json:"prompt"`
	Expected string `json:"expected,omitempty"` // 有值走精确/包含判定
}

// Dataset 数据集（JSONL 导入：每行 {prompt, expected}）。
type Dataset struct {
	Name  string `json:"name"`
	Cases []Case `json:"cases"`
}

// Config 评测配置。
type Config struct {
	Endpoint      string `json:"endpoint"`                 // OpenAI 兼容端点（含 /v1/chat/completions 全路径）
	APIKey        string `json:"api_key"`                  // 业务 Key（走网关则计量/trace 全链路生效）
	Model         string `json:"model"`                    // 评测目标（路由名或上游名）
	JudgeEndpoint string `json:"judge_endpoint,omitempty"` // LLM-as-Judge 端点（空=仅精确匹配）
	JudgeModel    string `json:"judge_model,omitempty"`
	JudgePrompt   string `json:"judge_prompt,omitempty"` // rubric 模板（{prompt}/{answer} 占位）
	Concurrency   int    `json:"concurrency"`            // 并发（默认 4；走网关限流自动生效）
}

// Result 评测报告。
type Result struct {
	ID         int64    `json:"id"`
	Model      string   `json:"model"`
	Status     string   `json:"status"`
	Total      int      `json:"total"`
	Passed     int      `json:"passed"`    // 精确/包含命中数
	Judged     int      `json:"judged"`    // judge 打分数
	AvgScore   float64  `json:"avg_score"` // judge 均分（1-5）
	PassRate   float64  `json:"pass_rate"` // (passed+score≥3)/total
	AvgLatency float64  `json:"avg_latency_ms"`
	Errors     int      `json:"errors"`
	CreatedAt  string   `json:"created_at"`
	Details    []Detail `json:"details,omitempty"`
}

// Detail 单条明细。
type Detail struct {
	Idx      int     `json:"idx"`
	Prompt   string  `json:"prompt"`
	Answer   string  `json:"answer"`
	Expected string  `json:"expected,omitempty"`
	Match    string  `json:"match"` // exact / contains / judge / none
	Score    float64 `json:"score"` // judge 分（无 judge 时 exact/contains=1 其余 0）
	Pass     bool    `json:"pass"`
	Latency  float64 `json:"latency_ms"`
	Error    string  `json:"error,omitempty"`
}

// Store 评测存储。
type Store struct{ DB *sql.DB }

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	s := &Store{DB: db}
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS evals (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	model TEXT NOT NULL, status TEXT NOT NULL,
	total INTEGER NOT NULL DEFAULT 0, passed INTEGER NOT NULL DEFAULT 0,
	judged INTEGER NOT NULL DEFAULT 0, avg_score REAL NOT NULL DEFAULT 0,
	pass_rate REAL NOT NULL DEFAULT 0, avg_latency_ms REAL NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0,
	dataset TEXT NOT NULL DEFAULT '[]', details TEXT NOT NULL DEFAULT '[]',
	created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);`)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// Create 落一条 pending 评测（dataset 存 JSONL 数组）。
func (s *Store) Create(model string, ds Dataset) (int64, error) {
	if model == "" || len(ds.Cases) == 0 {
		return 0, fmt.Errorf("model 与数据集（≥1 条）必填")
	}
	dsJSON, _ := json.Marshal(ds)
	res, err := s.DB.Exec(`INSERT INTO evals (model, status, total, dataset, created_at, updated_at)
		VALUES (?,?,?,?,?,?)`, model, StatusPending, len(ds.Cases), string(dsJSON), now(), now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// SetStatus 状态迁移。
func (s *Store) SetStatus(id int64, status string) error {
	res, err := s.DB.Exec(`UPDATE evals SET status=?, updated_at=? WHERE id=?`, status, now(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("评测 %d 不存在", id)
	}
	return nil
}

// SaveResult 写结果与明细。
func (s *Store) SaveResult(id int64, r Result) error {
	details, _ := json.Marshal(r.Details)
	_, err := s.DB.Exec(`UPDATE evals SET status=?, passed=?, judged=?, avg_score=?, pass_rate=?,
		avg_latency_ms=?, errors=?, details=?, updated_at=? WHERE id=?`,
		StatusDone, r.Passed, r.Judged, r.AvgScore, r.PassRate, r.AvgLatency, r.Errors,
		string(details), now(), id)
	return err
}

// Get 报告（含明细）。
func (s *Store) Get(id int64) (*Result, error) {
	r := &Result{}
	var details string
	var status string
	err := s.DB.QueryRow(`SELECT id, model, status, total, passed, judged, avg_score, pass_rate,
		avg_latency_ms, errors, details, created_at FROM evals WHERE id=?`, id).
		Scan(&r.ID, &r.Model, &status, &r.Total, &r.Passed, &r.Judged, &r.AvgScore, &r.PassRate,
			&r.AvgLatency, &r.Errors, &details, &r.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("评测 %d 不存在", id)
	}
	if err != nil {
		return nil, err
	}
	r.Status = status
	if status == StatusDone {
		_ = json.Unmarshal([]byte(details), &r.Details)
	}
	return r, nil
}

// List 报告列表（不含明细）。
func (s *Store) List() ([]*Result, error) {
	rows, err := s.DB.Query(`SELECT id, model, status, total, passed, judged, avg_score, pass_rate,
		avg_latency_ms, errors, created_at FROM evals ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Result
	for rows.Next() {
		r := &Result{}
		if err := rows.Scan(&r.ID, &r.Model, &r.Status, &r.Total, &r.Passed, &r.Judged, &r.AvgScore,
			&r.PassRate, &r.AvgLatency, &r.Errors, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ParseJSONL 数据集 JSONL 解析（每行一个 {prompt, expected}；空行/坏行跳过并报数）。
func ParseJSONL(raw []byte) (Dataset, int, error) {
	ds := Dataset{}
	skipped := 0
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var c Case
		if err := json.Unmarshal([]byte(line), &c); err != nil || c.Prompt == "" {
			skipped++
			continue
		}
		if c.Expected != "" {
			_ = i
		}
		ds.Cases = append(ds.Cases, c)
	}
	return ds, skipped, nil
}

// JudgeRubric 默认 judge rubric（{prompt}/{answer}/{expected} 占位）。
const JudgeRubric = `你是评审员。针对以下问题与回答，按正确性/完整性/简洁性打 1-5 分。
问题：{prompt}
回答：{answer}
参考答案：{expected}
只输出 JSON：{"score": 1-5, "reason": "一句话理由"}`
