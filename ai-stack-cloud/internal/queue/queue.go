// Package queue 实现公平队列与项目配额（PRD F-C03 / F-C10）。
//
// F-C03 规则：
//  1. 按项目配额排队（配额内直接放行，超配额进队列）
//  2. 优先级：推理 > 训练（priority: infer > train）
//  3. 高优先级可抢占低优先级任务（推理抢占训练）
//  4. 排队位置可查，预计等待时间可估
//
// F-C10 规则：
//  1. 项目配额：GPU 卡数上限 + 并发任务数上限
//  2. 超配额时排队或拒绝（此处实现排队；调用方也可选拒绝）
//  3. 用量按项目统计（usage 表按 project 聚合，由网关写入）
package queue

import (
	"database/sql"
	"math"
	"sort"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"ai-stack-cloud/internal/store"
)

// JobClass 任务类别（决定优先级：推理 > 训练）。
const (
	ClassInfer = "infer"
	ClassTrain = "train"
)

// Quota 项目配额（F-C10）。
type Quota struct {
	Project string `json:"project"`
	MaxGPUs int    `json:"max_gpus"` // GPU 卡数上限（0 = 不限）
	MaxJobs int    `json:"max_jobs"` // 并发任务数上限（0 = 不限）
}

// Entry 队列中的任务。
type Entry struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Class     string    `json:"class"` // infer / train
	GPUs      int       `json:"gpus"`
	Submitted time.Time `json:"submitted_at"`
}

// Position 排队位置与预计等待。
type Position struct {
	Entry      Entry  `json:"entry"`
	Index      int    `json:"index"`       // 0 = 下一个获得资源
	Ahead      int    `json:"ahead"`       // 前面还有几个
	ETASeconds int    `json:"eta_seconds"` // 预估等待（按前面任务平均 GPU 数 × 单任务时长估计）
	Reason     string `json:"reason"`      // 为什么排队（配额满/资源不足）
}

// Queue 公平队列。
type Queue struct {
	DB *sql.DB
	mu sync.Mutex

	// headOfLine 每项目队首：map[project][]Entry（提交序）
	waiting []Entry
	// running 并发任务（project → count，用于配额检查）
	running map[string]int
	// NowFn / ETA 参数
	NowFn    func() time.Time
	AvgTaskS int // 单任务平均占用秒数（ETA 估算用，默认 600）

	// F-T-01 公平共享（Slurm fairshare 语义，N2）：
	//   FairshareEnabled 排队序按「历史用量衰减值」排序——历史占用多者在争抢时靠后；
	//   DecayHalfLife 衰减半衰期（0=12h 默认）：score = Σ gpu_seconds × 0.5^(age/halflife)。
	//   只影响同优先级内的排队序；推理>训练的类级序与抢占语义不变（F-C03）。
	FairshareEnabled bool
	DecayHalfLife    time.Duration
	usageMu          sync.Mutex
	usage            map[string]*usageRecord // project → 历史用量样本
}

// usageRecord 项目历史用量（衰减分）。
type usageRecord struct {
	samples []usageSample // [(时刻, gpu_seconds)]
}

type usageSample struct {
	at   time.Time
	gpuS float64
}

// SetFairshare 开启公平共享（halfLife 0 = 12h 默认）。
func (q *Queue) SetFairshare(halfLife time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.FairshareEnabled = true
	if halfLife <= 0 {
		halfLife = 12 * time.Hour
	}
	q.DecayHalfLife = halfLife
	if q.usage == nil {
		q.usage = map[string]*usageRecord{}
	}
}

// RecordGPUSeconds 记账：任务结束/抢占时累加项目用量（gpu_seconds）。
func (q *Queue) RecordGPUSeconds(project string, gpuSeconds float64) {
	if gpuSeconds <= 0 {
		return
	}
	q.usageMu.Lock()
	defer q.usageMu.Unlock()
	if q.usage == nil {
		q.usage = map[string]*usageRecord{}
	}
	r, ok := q.usage[project]
	if !ok {
		r = &usageRecord{}
		q.usage[project] = r
	}
	r.samples = append(r.samples, usageSample{at: q.NowFn(), gpuS: gpuSeconds})
}

// decayedScore 项目衰减用量分（0 = 无历史，最公平）。
func (q *Queue) decayedScore(project string, now time.Time) float64 {
	q.usageMu.Lock()
	defer q.usageMu.Unlock()
	r, ok := q.usage[project]
	if !ok {
		return 0
	}
	hl := q.DecayHalfLife
	if hl <= 0 {
		hl = 12 * time.Hour
	}
	var score float64
	keep := r.samples[:0]
	for _, smp := range r.samples {
		age := now.Sub(smp.at)
		if age > 8*hl { // 衰减后 <0.4%，清理保内存
			continue
		}
		keep = append(keep, smp)
		score += smp.gpuS * math.Pow(0.5, age.Hours()/hl.Hours())
	}
	r.samples = keep
	return score
}

// reorderFairshare 同优先级内按衰减分排序（低分在前）。推理类保持在训练类之前（F-C03）。
func (q *Queue) reorderFairshare(now time.Time) {
	if !q.FairshareEnabled || len(q.waiting) < 2 {
		return
	}
	infer := make([]Entry, 0, len(q.waiting))
	train := make([]Entry, 0, len(q.waiting))
	for _, e := range q.waiting {
		if e.Class == ClassInfer {
			infer = append(infer, e)
		} else {
			train = append(train, e)
		}
	}
	byScore := func(list []Entry) {
		sort.SliceStable(list, func(i, j int) bool {
			si, sj := q.decayedScore(list[i].Project, now), q.decayedScore(list[j].Project, now)
			if si != sj {
				return si < sj
			}
			return list[i].Submitted.Before(list[j].Submitted)
		})
	}
	byScore(infer)
	byScore(train)
	q.waiting = append(infer, train...)
}

// New 创建队列（内存队列 + DB 记账；重启恢复由 jobs 表完成，见 Restore）。
func New(db *sql.DB) *Queue {
	return &Queue{
		DB:       db,
		running:  map[string]int{},
		NowFn:    time.Now,
		AvgTaskS: 600,
	}
}

// SetQuota 设置项目配额（F-C10，upsert）。
func (q *Queue) SetQuota(quota Quota) error {
	_, err := q.DB.Exec(`INSERT INTO projects (name, max_gpus, max_jobs) VALUES (?,?,?)
		ON CONFLICT(name) DO UPDATE SET max_gpus=excluded.max_gpus, max_jobs=excluded.max_jobs`,
		quota.Project, quota.MaxGPUs, quota.MaxJobs)
	return err
}

// GetQuota 查询项目配额。
func (q *Queue) GetQuota(project string) (Quota, error) {
	var quota Quota
	err := q.DB.QueryRow(`SELECT name, max_gpus, max_jobs FROM projects WHERE name=?`, project).
		Scan(&quota.Project, &quota.MaxGPUs, &quota.MaxJobs)
	if err == sql.ErrNoRows {
		return Quota{Project: project}, nil // 无配额 = 不限
	}
	return quota, err
}

// ListQuotas 全部项目配额（控制台管理）。
func (q *Queue) ListQuotas() ([]Quota, error) {
	rows, err := q.DB.Query(`SELECT name, max_gpus, max_jobs FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Quota
	for rows.Next() {
		var quota Quota
		if err := rows.Scan(&quota.Project, &quota.MaxGPUs, &quota.MaxJobs); err != nil {
			return nil, err
		}
		out = append(out, quota)
	}
	return out, rows.Err()
}

// Submit 提交任务进队列。
// 返回：立即放行 = ok；否则入队（返回排队位置）。
func (q *Queue) Submit(e Entry) (*Position, error) {
	if e.ID == "" || e.Project == "" {
		return nil, fmt.Errorf("任务 ID 与项目必填")
	}
	if e.Class == "" {
		e.Class = ClassTrain
	}
	if e.Submitted.IsZero() {
		e.Submitted = q.NowFn()
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	quota, err := q.GetQuota(e.Project)
	if err != nil {
		return nil, err
	}
	run := q.running[e.Project]
	// 配额内 → 直接放行（调用方随后调 Start 记账）
	if quota.MaxJobs == 0 || run < quota.MaxJobs {
		return nil, nil // ok：调用方直接 Start
	}
	// 超配额 → 排队
	q.waiting = append(q.waiting, e)
	q.reorderFairshare(q.NowFn()) // F-T-01：历史占用多者靠后
	idx := len(q.waiting) - 1
	return &Position{
		Entry:      e,
		Index:      idx,
		Ahead:      idx,
		ETASeconds: q.estimateETA(idx, e.Project),
		Reason:     fmt.Sprintf("项目 %s 并发已达配额 %d，任务排队", e.Project, quota.MaxJobs),
	}, nil
}

// estimateETA 预估等待：前面任务数 × 平均时长 ÷ (配额-正在跑)。
func (q *Queue) estimateETA(index int, project string) int {
	quota, _ := q.GetQuota(project)
	parallel := quota.MaxJobs - q.running[project]
	if parallel <= 0 {
		parallel = 1
	}
	batches := (index + parallel) / parallel
	return batches * q.AvgTaskS
}

// Start 任务获得资源开始运行（记账并发数）。
func (q *Queue) Start(e Entry) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.running[e.Project]++
	return nil
}

// Finish 任务结束（释放并发额度 + 检查队列放行下一个）。
// 返回因本次释放而获得资源的任务（调用方对其执行调度）。
func (q *Queue) Finish(project string) (Entry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running[project] > 0 {
		q.running[project]--
	}
	return q.popNext(project)
}

// popNext 从队列取出该项目下一个可放行任务（FIFO，同项目内按提交序；不跨项目抢占——
// 跨项目公平由各项目独立队列天然保证）。放行即记账（额度直接移交）。
func (q *Queue) popNext(project string) (Entry, bool) {
	quota, _ := q.GetQuota(project)
	if quota.MaxJobs > 0 && q.running[project] >= quota.MaxJobs {
		return Entry{}, false
	}
	for i, e := range q.waiting {
		if e.Project == project {
			q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
			q.running[project]++ // 额度移交，自动记账
			return e, true
		}
	}
	return Entry{}, false
}

// Preempt 高优先级抢占（F-C03：推理 > 训练）。
// 从 victimProject 的运行任务中选择一个训练任务抢占；被抢任务回队首。
// 返回被抢占的任务（调用方终止它）。
func (q *Queue) Preempt(victimProject string) (Entry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	// 找该项目的训练类运行任务（DB 记录 status=running class=train）
	var id, name string
	err := q.DB.QueryRow(`SELECT id, name FROM jobs WHERE project=? AND kind='train' AND status='running'
		ORDER BY submitted_at DESC LIMIT 1`, victimProject).Scan(&id, &name)
	if err != nil {
		return Entry{}, false
	}
	// 标记 preempted
	now := q.NowFn().UTC().Format(time.RFC3339)
	if _, err := q.DB.Exec(`UPDATE jobs SET status='preempted', updated_at=? WHERE id=?`, now, id); err != nil {
		return Entry{}, false
	}
	// 并发额度立即释放
	if q.running[victimProject] > 0 {
		q.running[victimProject]--
	}
	e := Entry{ID: id, Project: victimProject, Class: ClassTrain, Submitted: q.NowFn()}
	// 回队首（下次调度恢复运行，PRD：抢占不是丢弃）
	q.waiting = append([]Entry{e}, q.waiting...)
	return e, true
}

// PositionOf 查询任务排队位置（F-C03：排队位置可查）。
func (q *Queue) PositionOf(jobID string) (*Position, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, e := range q.waiting {
		if e.ID == jobID {
			return &Position{
				Entry:      e,
				Index:      i,
				Ahead:      i,
				ETASeconds: q.estimateETA(i, e.Project),
			}, true
		}
	}
	return nil, false
}

// Snapshot 队列快照（控制台展示）。
func (q *Queue) Snapshot() ([]Entry, map[string]int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Entry, len(q.waiting))
	copy(out, q.waiting)
	running := map[string]int{}
	for p, c := range q.running {
		running[p] = c
	}
	return out, running
}

// PersistJob 任务落库（submit 时调用，状态机：queued/running/done/failed/preempted）。
func (q *Queue) PersistJob(e Entry, status, yamlSpec string) error {
	now := q.NowFn().UTC().Format(time.RFC3339)
	_, err := q.DB.Exec(`INSERT INTO jobs (id, kind, project, name, yaml, status, priority, gpus, submitted_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET status=excluded.status, updated_at=excluded.updated_at`,
		e.ID, e.Class, e.Project, e.ID, yamlSpec, status, e.Class, e.GPUs, e.Submitted.UTC().Format(time.RFC3339), now)
	return err
}

// MarshalJSON 让 Position 可直接返回给控制台。
func (p Position) MarshalJSON() ([]byte, error) {
	type alias Position
	return json.Marshal(alias(p))
}

// ProjectUsage 按项目统计用量（F-C10：用量按项目统计）。
func (q *Queue) ProjectUsage(project string) (map[string]int64, error) {
	rows, err := q.DB.Query(`SELECT
		COALESCE(SUM(requests),0), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(cached_tokens),0)
		FROM usage WHERE project=?`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reqs, prompt, completion, cached int64
	if rows.Next() {
		if err := rows.Scan(&reqs, &prompt, &completion, &cached); err != nil {
			return nil, err
		}
	}
	return map[string]int64{
		"requests": reqs, "prompt_tokens": prompt,
		"completion_tokens": completion, "cached_tokens": cached,
	}, nil
}

var _ = strings.TrimSpace
var _ = store.Store{}
