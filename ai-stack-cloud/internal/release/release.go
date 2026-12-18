// Package release 实现灰度发布（C08）——发布控制器（原 Python release-controller）的 Go 版并入。
//
// 语义与 Python 版一致：
//   - 状态机 pending → promoting → canary → done / rolling_back → rolled_back
//   - 步进 steps [{weight, observe_s}]；每步观察窗内采集网关指标（trace/monitor 系列）判门禁
//   - 门禁：p99 ≤ 阈值、error_rate ≤ 阈值、样本 ≥ min_samples（不足按失败，不跳过）
//   - 同一路由同时只允许一个进行中的发布（SQLite 部分唯一约束模拟）
//   - 回滚：权重复位为基线 target（old 100%），幂等
//
// 与 Python 版的差异：目标网关是自研 cloudgw（PUT /admin/routes 权重）而非 GPUStack API；
// 观测源是 internal/monitor 时序（engine.p99/<route>）而非 Envoy 直抓。
package release

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Status 发布状态。
const (
	StatusPending     = "pending"
	StatusPromoting   = "promoting"
	StatusCanary      = "canary"
	StatusDone        = "done"
	StatusRollingBack = "rolling_back"
	StatusRolledBack  = "rolled_back"
)

// Step 一个放量步进。
type Step struct {
	Weight   int `json:"weight"`
	ObserveS int `json:"observe_s"`
}

// Release 一个发布单。
type Release struct {
	ID         int64   `json:"id"`
	Route      string  `json:"route"`
	NewModel   string  `json:"new_model"`  // 新版本模型（cloudgw target model 名）
	OldWeight  int     `json:"old_weight"` // 基线权重（回滚目标）
	Steps      []Step  `json:"steps"`
	StepIdx    int     `json:"step_idx"`
	Status     string  `json:"status"`
	FailReason string  `json:"fail_reason,omitempty"`
	Gates      GateCfg `json:"gates"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
}

// GateCfg 门禁配置。
type GateCfg struct {
	P99Ms       float64 `json:"p99_ms"`        // 0 = 不判
	ErrorRate   float64 `json:"error_rate"`    // 0 = 不判
	MinSamples  int64   `json:"min_samples"`   // 0 = 不判
	MinPassRate float64 `json:"min_pass_rate"` // F-D1-04 评测门禁：0 = 不判；canary 步进前跑评测集，pass_rate 低于阈值自动 abort（百分比 0-100）
}

// Observation 一步观察结果。
type Observation struct {
	Samples  int64   `json:"samples"`
	P99Ms    float64 `json:"p99_ms"`
	ErrorPct float64 `json:"error_pct"`
	Pass     bool    `json:"pass"`
	Reason   string  `json:"reason,omitempty"`
}

// Observer 观测接口（monitor 系列查询注入）。
type Observer interface {
	// Observe 窗口内 route 的样本数/p99/error_pct。
	Observe(route string, from time.Time) (samples int64, p99 float64, errPct float64, err error)
}

// WeightSetter 权重设置接口（cloudgw 路由热更注入）。
type WeightSetter interface {
	// SetWeights 路由名 → new 权重与 old（基线）权重分配。
	SetWeights(route, newModel string, newWeight, oldWeight int) error
}

// Store 发布存储（SQLite）。
type Store struct {
	DB *sql.DB
	mu sync.Mutex
}

// NewStore 迁移。
func NewStore(db *sql.DB) (*Store, error) {
	s := &Store{DB: db}
	// 进行中唯一约束：status IN (pending,promoting,canary,rolling_back) 的路由唯一——
	// SQLite 无部分唯一索引跨多值，用触发器实现。
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS releases (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		route TEXT NOT NULL,
		new_model TEXT NOT NULL,
		old_weight INTEGER NOT NULL DEFAULT 100,
		steps TEXT NOT NULL,
		step_idx INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL,
		fail_reason TEXT NOT NULL DEFAULT '',
		gates TEXT NOT NULL DEFAULT '{}',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_releases_route ON releases(route, status);
	CREATE TRIGGER IF NOT EXISTS trg_release_single_active
	BEFORE INSERT ON releases
	WHEN NEW.status IN ('pending','promoting','canary','rolling_back')
	 AND EXISTS (SELECT 1 FROM releases WHERE route=NEW.route AND status IN ('pending','promoting','canary','rolling_back'))
	BEGIN
		SELECT RAISE(ABORT, '同一路由已有进行中的发布');
	END;`)
	return s, err
}

// Orchestrator 编排器。
type Orchestrator struct {
	Store    *Store
	Observer Observer
	Weights  WeightSetter
	NowFn    func() time.Time
	// ObserveInterval 观察窗采样间隔（默认 5s）
	ObserveInterval time.Duration
	// EvalHook F-D1-04 评测门禁（可选）：canary 步进前对新模型跑评测集，
	// 返回 (passRate 0-100, err)。非 nil 且 gates.MinPassRate>0 时启用——
	// passRate < MinPassRate → 该步门禁失败 → 自动回滚（与观察窗门禁同一闭环）。
	EvalHook func(route, newModel string) (float64, error)

	abortsMu sync.Mutex
	aborts   map[int64]bool // 请求中止的发布 id（Run 观察窗轮询）
}

// Create 创建发布单（同路由唯一进行中校验由触发器强制）。
func (o *Orchestrator) Create(route, newModel string, steps []Step, gates GateCfg) (*Release, error) {
	if route == "" || newModel == "" {
		return nil, fmt.Errorf("route 与 new_model 必填")
	}
	if len(steps) == 0 {
		return nil, fmt.Errorf("steps 至少一步")
	}
	last := steps[len(steps)-1]
	if last.Weight != 100 {
		return nil, fmt.Errorf("最后一步权重必须 100（全量），得到 %d", last.Weight)
	}
	for i := 1; i < len(steps); i++ {
		if steps[i].Weight <= steps[i-1].Weight {
			return nil, fmt.Errorf("步进权重必须递增（step%d=%d ≤ step%d=%d）", i, steps[i].Weight, i-1, steps[i-1].Weight)
		}
	}
	now := o.now().UTC().Format(time.RFC3339)
	stepsJSON := marshalSteps(steps)
	gatesJSON := marshalJSON(gates)
	res, err := o.Store.DB.Exec(`INSERT INTO releases
		(route,new_model,old_weight,steps,step_idx,status,fail_reason,gates,created_at,updated_at)
		VALUES (?,?,100,?,0,?,'',?,?,?)`,
		route, newModel, stepsJSON, StatusPending, gatesJSON, now, now)
	if err != nil {
		if strings.Contains(err.Error(), "同一路由") {
			return nil, fmt.Errorf("同一路由 %s 已有进行中的发布（同一路由同时只允许一个）", route)
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return o.Get(id)
}

// Get 查询。
func (o *Orchestrator) Get(id int64) (*Release, error) {
	row := o.Store.DB.QueryRow(`SELECT id,route,new_model,old_weight,steps,step_idx,status,fail_reason,gates,created_at,updated_at
		FROM releases WHERE id=?`, id)
	r := &Release{}
	var stepsJSON, gatesJSON string
	if err := row.Scan(&r.ID, &r.Route, &r.NewModel, &r.OldWeight, &stepsJSON, &r.StepIdx,
		&r.Status, &r.FailReason, &gatesJSON, &r.CreatedAt, &r.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("发布 %d 不存在", id)
		}
		return nil, err
	}
	r.Steps = unmarshalSteps(stepsJSON)
	r.Gates = unmarshalGates(gatesJSON)
	return r, nil
}

// List 全量（按 id 倒序）。
func (o *Orchestrator) List() ([]Release, error) {
	rows, err := o.Store.DB.Query(`SELECT id,route,new_model,old_weight,steps,step_idx,status,fail_reason,gates,created_at,updated_at
		FROM releases ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		r := Release{}
		var stepsJSON, gatesJSON string
		if err := rows.Scan(&r.ID, &r.Route, &r.NewModel, &r.OldWeight, &stepsJSON, &r.StepIdx,
			&r.Status, &r.FailReason, &gatesJSON, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Steps = unmarshalSteps(stepsJSON)
		r.Gates = unmarshalGates(gatesJSON)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Run 执行发布（前台阻塞；每步：PUT 权重 → probe → 观察窗 → 门禁）。
// 失败/中止自动回滚（权重复位 old=100%）。
func (o *Orchestrator) Run(id int64) (*Release, error) {
	r, err := o.Get(id)
	if err != nil {
		return nil, err
	}
	if r.Status != StatusPending {
		return nil, fmt.Errorf("发布 %d 状态 %s，仅 pending 可执行", id, r.Status)
	}
	o.setStatus(id, StatusPromoting, "")
	// 基线观察窗（old 权重 100% 下采 p99 基线）
	if o.Weights == nil || o.Observer == nil {
		o.rollback(id, "Observer/Weights 未注入")
		return o.fail(id, "Observer/Weights 未注入")
	}
	var baselineP99 float64
	if s, p99, _, err := o.Observer.Observe(r.Route, o.now().Add(-time.Minute)); err == nil && s > 0 {
		baselineP99 = p99
	}
	for i, step := range r.Steps {
		o.setStep(id, i)
		// F-D1-04 评测门禁（步进前）：MinPassRate>0 且 hook 注入时自动跑评测，
		// 不达标 → 不推流量、直接回滚（验收：pass_rate < 阈值自动 abort）。
		if o.EvalHook != nil && r.Gates.MinPassRate > 0 {
			pr, herr := o.EvalHook(r.Route, r.NewModel)
			if herr != nil {
				o.rollback(id, "评测门禁执行失败: "+herr.Error())
				return o.fail(id, fmt.Sprintf("step%d(%d%%) 评测门禁执行失败: %s", i, step.Weight, herr.Error()))
			}
			if pr < r.Gates.MinPassRate {
				o.rollback(id, fmt.Sprintf("评测门禁失败: pass_rate %.1f%% < %.1f%%", pr, r.Gates.MinPassRate))
				return o.fail(id, fmt.Sprintf("step%d(%d%%) 评测门禁失败: pass_rate %.1f%% < %.1f%%（自动回滚）",
					i, step.Weight, pr, r.Gates.MinPassRate))
			}
		}
		// 推进权重：new=step.Weight，old=100-new
		if err := o.Weights.SetWeights(r.Route, r.NewModel, step.Weight, 100-step.Weight); err != nil {
			o.rollback(id, "权重推进失败: "+err.Error())
			return o.fail(id, "权重推进失败: "+err.Error())
		}
		// 观察窗
		interval := o.ObserveInterval
		if interval <= 0 {
			interval = 5 * time.Second
		}
		deadline := o.now().Add(time.Duration(step.ObserveS) * time.Second)
		var last Observation
		for {
			time.Sleep(interval)
			if o.isAborted(id) {
				return o.fail(id, "人工中止（观察窗中断）")
			}
			// deadline 判断必须在 Observe 之前：流量停止后滑动窗口变空，
			// Observe 会持续报 no samples——若先 continue 跳过 deadline 判断，
			// 发布会永远卡在观察窗（212 真机实测发现的死循环 bug）。
			if o.now().After(deadline) {
				break
			}
			samples, p99, errPct, err := o.Observer.Observe(r.Route, o.now().Add(-time.Duration(step.ObserveS)*time.Second))
			if err != nil {
				continue
			}
			last = Observation{Samples: samples, P99Ms: p99, ErrorPct: errPct}
			last.Pass, last.Reason = evalGates(r.Gates, last, baselineP99)
		}
		o.setStatus(id, StatusCanary, "")
		if !last.Pass {
			o.rollback(id, "门禁失败: "+last.Reason)
			return o.fail(id, fmt.Sprintf("step%d(%d%%) 门禁失败: %s", i, step.Weight, last.Reason))
		}
	}
	// 全量完成：new=100
	if err := o.Weights.SetWeights(r.Route, r.NewModel, 100, 0); err != nil {
		o.rollback(id, "全量推进失败: "+err.Error())
		return o.fail(id, "全量推进失败: "+err.Error())
	}
	o.setStatus(id, StatusDone, "")
	return o.Get(id)
}

// Abort 中止（幂等回滚）。
// pending/rolling_back 态：Run 未启动或已过回滚点，无观察窗循环在跑，
// 直接置终态 rolled_back（否则同路由唯一触发器永远不释放，后续 Create
// 全部被拒——212 真机实测发现的锁死 bug；服务崩溃后孤儿发布同理）。
// promoting/canary 态：置 aborts 标记，Run 的观察窗循环轮询到后走 fail 收尾
// （不能直接改终态：活动 Run 随后的 setStatus 会把 rolled_back 覆盖回 canary/done）。
func (o *Orchestrator) Abort(id int64) (*Release, error) {
	r, err := o.Get(id)
	if err != nil {
		return nil, err
	}
	if r.Status == StatusDone || r.Status == StatusRolledBack {
		return nil, fmt.Errorf("发布 %d 已终态（%s）", id, r.Status)
	}
	if r.Status == StatusPending || r.Status == StatusRollingBack {
		o.rollback(id, "人工中止")
		return o.fail(id, "人工中止")
	}
	o.abortMu()
	o.aborts[id] = true
	o.abortMuUnlock()
	o.rollback(id, "人工中止")
	return o.Get(id)
}

// RecoverOrphans 服务启动时收尾孤儿发布（上次进程崩溃/重启遗留的非终态）。
// 全部按 rolled_back 收尾：发布进行中进程没了，权重状态不可知，回滚到基线
// 是最安全终态；网关叠加层在内存中，重启即清空，这里只需释放同路由唯一
// 触发器并留下可审计的终态记录（《灰度发布方案》风险表「控制器崩溃」项）。
// 仅应在启动路径、任何 Run 开始之前调用。
func (o *Orchestrator) RecoverOrphans() (int, error) {
	rows, err := o.Store.DB.Query(`SELECT id FROM releases WHERE status IN ('pending','promoting','canary','rolling_back')`)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		o.rollback(id, "服务重启中断，自动回滚")
		_, _ = o.fail(id, "服务重启中断，自动回滚")
	}
	return len(ids), nil
}

func (o *Orchestrator) abortMu() {
	o.abortsMu.Lock()
	if o.aborts == nil {
		o.aborts = map[int64]bool{} // 锁内惰性初始化（避免与 isAborted 的读竞争 map 指针）
	}
}

func (o *Orchestrator) abortMuUnlock() { o.abortsMu.Unlock() }

func (o *Orchestrator) isAborted(id int64) bool {
	o.abortsMu.Lock()
	defer o.abortsMu.Unlock()
	return o.aborts[id]
}

func (o *Orchestrator) rollback(id int64, reason string) {
	r, err := o.Get(id)
	if err != nil {
		return
	}
	o.setStatus(id, StatusRollingBack, reason)
	_ = o.Weights.SetWeights(r.Route, r.NewModel, 0, 100) // 基线复位 old=100
}

func (o *Orchestrator) fail(id int64, reason string) (*Release, error) {
	o.setStatus(id, StatusRolledBack, reason)
	return o.Get(id)
}

func (o *Orchestrator) setStatus(id int64, status, failReason string) {
	now := o.now().UTC().Format(time.RFC3339)
	_, _ = o.Store.DB.Exec(`UPDATE releases SET status=?, fail_reason=CASE WHEN ?='' THEN fail_reason ELSE ? END, updated_at=? WHERE id=?`,
		status, failReason, failReason, now, id)
}

func (o *Orchestrator) setStep(id int64, idx int) {
	_, _ = o.Store.DB.Exec(`UPDATE releases SET step_idx=?, updated_at=? WHERE id=?`, idx, o.now().UTC().Format(time.RFC3339), id)
}

func (o *Orchestrator) now() time.Time {
	if o.NowFn != nil {
		return o.NowFn()
	}
	return time.Now()
}

// evalGates 门禁判定（与 Python gates.py 同语义：样本不足按失败）。
func marshalSteps(steps []Step) string {
	b, _ := json.Marshal(steps)
	return string(b)
}

func unmarshalSteps(j string) []Step {
	var out []Step
	_ = json.Unmarshal([]byte(j), &out)
	return out
}

func marshalJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func unmarshalGates(j string) GateCfg {
	var g GateCfg
	_ = json.Unmarshal([]byte(j), &g)
	return g
}

func evalGates(g GateCfg, obs Observation, baselineP99 float64) (bool, string) {
	if g.MinSamples > 0 && obs.Samples < g.MinSamples {
		return false, fmt.Sprintf("样本不足: %d < %d（按失败处理）", obs.Samples, g.MinSamples)
	}
	if g.ErrorRate > 0 && obs.ErrorPct > g.ErrorRate*100 {
		return false, fmt.Sprintf("error_rate %.2f%% > %.2f%%", obs.ErrorPct, g.ErrorRate*100)
	}
	if g.P99Ms > 0 && baselineP99 > 0 && obs.P99Ms > baselineP99*1.2 {
		return false, fmt.Sprintf("p99 %.0fms > 基线×1.2（%.0fms）", obs.P99Ms, baselineP99*1.2)
	}
	if g.P99Ms > 0 && obs.P99Ms > g.P99Ms {
		return false, fmt.Sprintf("p99 %.0fms > %.0fms", obs.P99Ms, g.P99Ms)
	}
	return true, ""
}
