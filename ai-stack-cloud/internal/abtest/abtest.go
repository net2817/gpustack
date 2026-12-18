// Package abtest 实现模型/提示词 A/B 实验（PRD F-B-05，N2 P1）。
//
// 复用既有机制不做新基础设施：
//   - 流量分配：cloudgw 灰度叠加层（SetRouteWeights canary）——A 臂=基线、
//     B 臂=叠加项（两臂流量按权重稳定分发已由真机验证）
//   - 质量臂：evals 对两臂模型各跑一次评测（pass_rate/avg_score）
//   - 业务臂：usage 表按 model 分桶（请求/token/成本）、request_traces 按
//     model 分桶（P99/错误率/TTFT）
//   - 报告：Report 对比三列（质量/成本/延迟）+ 显著性粗判（样本量与倍数差）
//
// 生命周期：Create（建实验+设权重）→ Collect（聚合窗口数据）→ Report（对比）→
// Finish（摘权重回基线）。实验期中断由 Abort 收尾（幂等回滚语义复用）。
package abtest

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"time"
)

// Experiment A/B 实验。
type Experiment struct {
	ID         int64  `json:"id"`
	Route      string `json:"route"`       // 基线路由名
	ArmA       string `json:"arm_a"`       // A 臂 model（基线 target model）
	ArmB       string `json:"arm_b"`       // B 臂 model（叠加项/canary 名）
	WeightB    int    `json:"weight_b"`    // B 臂流量百分比
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at,omitempty"`
	Status     string `json:"status"` // running / finished / aborted
}

// ArmMetrics 单臂业务指标。
type ArmMetrics struct {
	Arm        string  `json:"arm"`
	Model      string  `json:"model"`
	Requests   int64   `json:"requests"`
	ErrorPct   float64 `json:"error_pct"`
	P99Ms      float64 `json:"p99_ms"`
	AvgMs      float64 `json:"avg_ms"`
	PromptTok  int64   `json:"prompt_tokens"`
	CompTok    int64   `json:"completion_tokens"`
	CostUSD    float64 `json:"cost_usd"`
	// PassRate 评测质量臂（有评测结果时；-1=无）
	PassRate float64 `json:"pass_rate"`
}

// Report 对比报告（质量/成本/延迟三列；F-B-05 验收）。
type Report struct {
	Experiment Experiment  `json:"experiment"`
	WindowH    int         `json:"window_hours"`
	ArmA       ArmMetrics  `json:"arm_a"`
	ArmB       ArmMetrics  `json:"arm_b"`
	Verdict    string      `json:"verdict"` // b_wins / a_wins / tie / insufficient
	Reason     string      `json:"reason"`
	Notes      []string    `json:"notes"`
}

// Store A/B 实验存储（abtests 表）。
type Store struct{ DB *sql.DB }

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS abtests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	route TEXT NOT NULL, arm_a TEXT NOT NULL, arm_b TEXT NOT NULL,
	weight_b INTEGER NOT NULL DEFAULT 20,
	started_at TEXT NOT NULL, ended_at TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'running'
)`); err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

// Create 建实验（running；权重设置由调用方经 cloudgw.SetRouteWeights 完成——
// 本包不 import cloudgw，依赖倒置；两臂流量分配即灰度叠加层语义）。
func (s *Store) Create(route, armA, armB string, weightB int) (*Experiment, error) {
	if route == "" || armA == "" || armB == "" {
		return nil, fmt.Errorf("route/arm_a/arm_b 必填")
	}
	if armA == armB {
		return nil, fmt.Errorf("两臂 model 相同（无实验意义）")
	}
	if weightB < 1 || weightB > 99 {
		return nil, fmt.Errorf("weight_b 须在 1-99（0/100 是发布不是实验）")
	}
	// 同路由只允许一个 running 实验
	var running int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM abtests WHERE route=? AND status='running'`, route).Scan(&running); err != nil {
		return nil, err
	}
	if running > 0 {
		return nil, fmt.Errorf("路由 %s 已有进行中的实验", route)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.DB.Exec(`INSERT INTO abtests (route,arm_a,arm_b,weight_b,started_at,status)
		VALUES (?,?,?,?,?,'running')`, route, armA, armB, weightB, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Experiment{ID: id, Route: route, ArmA: armA, ArmB: armB, WeightB: weightB,
		StartedAt: now, Status: "running"}, nil
}

// Finish 收尾（status=finished/aborted；摘权重由调用方完成）。
func (s *Store) Finish(id int64, status string) error {
	if status != "finished" && status != "aborted" {
		return fmt.Errorf("status 须 finished/aborted")
	}
	_, err := s.DB.Exec(`UPDATE abtests SET status=?, ended_at=? WHERE id=? AND status='running'`,
		status, time.Now().UTC().Format(time.RFC3339), id)
	return err
}

// Get 查实验。
func (s *Store) Get(id int64) (*Experiment, error) {
	e := &Experiment{}
	err := s.DB.QueryRow(`SELECT id,route,arm_a,arm_b,weight_b,started_at,ended_at,status FROM abtests WHERE id=?`, id).
		Scan(&e.ID, &e.Route, &e.ArmA, &e.ArmB, &e.WeightB, &e.StartedAt, &e.EndedAt, &e.Status)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("实验 %d 不存在", id)
	}
	return e, err
}

// List 列表（id 倒序）。
func (s *Store) List() ([]Experiment, error) {
	rows, err := s.DB.Query(`SELECT id,route,arm_a,arm_b,weight_b,started_at,ended_at,status FROM abtests ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Experiment
	for rows.Next() {
		var e Experiment
		if err := rows.Scan(&e.ID, &e.Route, &e.ArmA, &e.ArmB, &e.WeightB, &e.StartedAt, &e.EndedAt, &e.Status); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Collect 聚合两臂业务指标（窗口 = 实验开始时间至今；usage × 价格 + traces）。
// costOf 价格回调（由装配层注入 billing 口径；nil=不计成本）。
func (s *Store) Collect(e *Experiment, windowFrom time.Time, costOf func(model string, prompt, cached, completion int64) float64) (ArmMetrics, ArmMetrics, error) {
	armA, armB := ArmMetrics{Arm: "A", Model: e.ArmA, PassRate: -1}, ArmMetrics{Arm: "B", Model: e.ArmB, PassRate: -1}
	from := windowFrom.UTC().Format(time.RFC3339)
	// usage 按 model 分桶
	rows, err := s.DB.Query(`SELECT model, SUM(requests), SUM(prompt_tokens), SUM(completion_tokens), SUM(cached_tokens),
		SUM(CASE WHEN error_code!='' THEN requests ELSE 0 END)
		FROM usage WHERE ts>=? AND model IN (?,?) GROUP BY model`, from, e.ArmA, e.ArmB)
	if err != nil {
		return armA, armB, err
	}
	for rows.Next() {
		var model string
		var reqs, prompt, comp, cached, errs int64
		if err := rows.Scan(&model, &reqs, &prompt, &comp, &cached, &errs); err != nil {
			_ = rows.Close()
			return armA, armB, err
		}
		m := &armA
		if model == e.ArmB {
			m = &armB
		}
		m.Requests = reqs
		m.PromptTok = prompt
		m.CompTok = comp
		if reqs > 0 {
			m.ErrorPct = float64(errs) / float64(reqs) * 100
		}
		if costOf != nil {
			m.CostUSD = costOf(model, prompt, cached, comp)
		}
	}
	_ = rows.Close()
	// traces 按 model 分桶（P99/avg）
	trows, err := s.DB.Query(`SELECT model, total_ms, status FROM request_traces WHERE ts>=? AND model IN (?,?)`,
		from, e.ArmA, e.ArmB)
	if err != nil {
		return armA, armB, err
	}
	defer trows.Close()
	aLat, bLat := []float64{}, []float64{}
	for trows.Next() {
		var model string
		var ms float64
		var status int
		if err := trows.Scan(&model, &ms, &status); err != nil {
			return armA, armB, err
		}
		if model == e.ArmA {
			aLat = append(aLat, ms)
		} else if model == e.ArmB {
			bLat = append(bLat, ms)
		}
	}
	_ = trows.Close()
	armA.P99Ms, armA.AvgMs = p99avg(aLat)
	armB.P99Ms, armB.AvgMs = p99avg(bLat)
	return armA, armB, nil
}

func p99avg(lat []float64) (p99, avg float64) {
	if len(lat) == 0 {
		return 0, 0
	}
	sort.Float64s(lat)
	idx := int(math.Ceil(float64(len(lat))*0.99)) - 1
	if idx < 0 {
		idx = 0
	}
	var sum float64
	for _, v := range lat {
		sum += v
	}
	return lat[idx], sum / float64(len(lat))
}

// BuildReport 生成对比报告（质量/成本/延迟三列 + 判定）。
// 判定规则（样本充足 = 两臂 requests ≥ MinSamples）：
//   - 质量可判（两臂 PassRate ≥0）：pass_rate 差 ≥5 个百分点者胜；否则
//   - 成本+延迟综合：B 成本或延迟显著低（<0.8×对方）且错误率不劣化 → b_wins
//   - 其余 tie / insufficient
func BuildReport(e *Experiment, a, b ArmMetrics, minSamples int, notes []string) *Report {
	r := &Report{Experiment: *e, ArmA: a, ArmB: b, Notes: notes}
	if minSamples <= 0 {
		minSamples = 100
	}
	if a.Requests < int64(minSamples) || b.Requests < int64(minSamples) {
		r.Verdict = "insufficient"
		r.Reason = fmt.Sprintf("样本不足（A=%d B=%d，需各 ≥%d）——权重分配时长不够或流量太低", a.Requests, b.Requests, minSamples)
		return r
	}
	// 质量臂优先
	if a.PassRate >= 0 && b.PassRate >= 0 {
		diff := b.PassRate - a.PassRate
		if diff >= 5 {
			r.Verdict, r.Reason = "b_wins", fmt.Sprintf("质量：B pass_rate %.1f%% 高出 A %.1f%% 达 %.1f 点", b.PassRate, a.PassRate, diff)
			return r
		}
		if diff <= -5 {
			r.Verdict, r.Reason = "a_wins", fmt.Sprintf("质量：B pass_rate %.1f%% 低出 A %.1f%% 达 %.1f 点", b.PassRate, a.PassRate, -diff)
			return r
		}
		r.Notes = append(r.Notes, fmt.Sprintf("质量差异 %.1f 点 <5（tie 级），看成本/延迟", diff))
	}
	// 错误率不得劣化
	if b.ErrorPct > a.ErrorPct*2 && b.ErrorPct > 5 {
		r.Verdict, r.Reason = "a_wins", fmt.Sprintf("B 错误率 %.1f%% 显著劣于 A %.1f%%", b.ErrorPct, a.ErrorPct)
		return r
	}
	costWin := a.CostUSD > 0 && b.CostUSD < a.CostUSD*0.8
	latWin := a.AvgMs > 0 && b.AvgMs < a.AvgMs*0.8
	if costWin && latWin {
		r.Verdict, r.Reason = "b_wins", fmt.Sprintf("成本与延迟双优（成本 %.2f/%.2f，均延 %.0f/%.0fms）", b.CostUSD, a.CostUSD, b.AvgMs, a.AvgMs)
	} else if costWin {
		r.Verdict, r.Reason = "b_wins", fmt.Sprintf("成本优（B %.2f < 0.8×A %.2f）且错误率不劣化", b.CostUSD, a.CostUSD)
	} else if latWin {
		r.Verdict, r.Reason = "b_wins", fmt.Sprintf("延迟优（B 均延 %.0f < 0.8×A %.0f）且错误率不劣化", b.AvgMs, a.AvgMs)
	} else {
		r.Verdict, r.Reason = "tie", "质量平、成本延迟无显著差异（<0.8× 阈值未触）"
	}
	return r
}
