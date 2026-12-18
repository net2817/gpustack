// Package deployment 实现推理部署对象（Deployment：模型 × 副本 × 后端参数）。
//
// 对象模型（对齐 GPUStack 的中心对象；PRD v3.0 缺口补齐）：
//
//	Model（modelctl：权重/版本/元数据）
//	  └─ Deployment（本包：副本数、后端参数、状态机、失败重启；与模型解耦）
//	       ├─ Replica（实际引擎实例：节点、GPU、端口、句柄、状态）
//	       └─ Route（cloudgw 路由名 = Deployment 名；running 副本 endpoint → targets）
//
// 与旧模型的区别：此前"模型"直接当路由（模型即部署），副本/扩缩容/失败重启/回滚无处挂载；
// 引入 Deployment 后：模型可被多个 Deployment 引用（不同副本数/上下文/后端参数），
// 路由挂到 Deployment 名上，扩缩容与失败重启由 Controller.Reconcile 收敛。
//
// 状态机（Deployment 级）：
//
//	pending   —— 尚无副本，等待资源（message=调度拒绝原因）
//	deploying —— 有副本在启动中（starting）
//	running   —— running 副本数 == 期望副本数
//	degraded  —— 0 < running < 期望（部分可用）
//	failed    —— 全部副本失败且超过最大重启次数
//	stopped   —— 期望副本数 = 0（或手工停止）
//
// Replica 级：pending → starting → running → failed（→ 退避重启 → starting） / terminated
package deployment

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Deployment 状态常量。
const (
	StatusPending   = "pending"
	StatusDeploying = "deploying"
	StatusRunning   = "running"
	StatusDegraded  = "degraded"
	StatusFailed    = "failed"
	StatusStopped   = "stopped"
)

// Replica 状态常量。
const (
	ReplicaPending    = "pending"
	ReplicaStarting   = "starting"
	ReplicaRunning    = "running"
	ReplicaFailed     = "failed"
	ReplicaTerminated = "terminated"
)

// Spec 部署声明（与模型解耦：引用 model@version，不拥有权重）。
type Spec struct {
	Name           string            `json:"name"`                       // 部署名（= 网关路由名 / served-model-name）
	Model          string            `json:"model"`                      // 模型名（modelctl）
	Version        string            `json:"version"`                    // 模型版本（变体名 int8/fp8/awq... = 变体部署，F-D1-03）
	Engine         string            `json:"engine,omitempty"`           // vllm / sglang / llamacpp（空=模型元数据 engine，再空=vllm）
	Image          string            `json:"image,omitempty"`            // 覆盖引擎默认镜像（可选）
	Replicas       int               `json:"replicas"`                   // 期望副本数（0 = 缩到 0 / stopped）
	GPUsPerReplica int               `json:"gpus_per_replica,omitempty"` // 每副本卡数（TP；默认 1）
	CtxLen         int               `json:"ctx_len,omitempty"`          // 上下文长度（0 = 模型元数据 ctx_len）
	GpuMemUtil     float64           `json:"gpu_mem_util,omitempty"`     // vLLM --gpu-memory-utilization（0 = 引擎默认）
	ExtraArgs      []string          `json:"extra_args,omitempty"`       // 追加后端参数
	Labels         map[string]string `json:"labels,omitempty"`           // 调度约束（节点标签）
	// Role P/D 分离角色（F-I-03）：空=默认池 / prefill / decode。清单 deploy.role
	// 与 console 部署体均可声明；Controller.SetRoute 下发 targets 时携带 role，
	// 网关 pickTargetRole 按 X-PIME-Role 池过滤。默认关闭：空 Role 行为零变化。
	Role          string `json:"role,omitempty"`
	MaxRestarts   int    `json:"max_restarts,omitempty"`    // 单副本最大重启次数（默认 3）
	StartTimeoutS int    `json:"start_timeout_s,omitempty"` // 启动健康检查窗口秒（默认 300；慢节点/大模型冷启动调大）
}

// Replica 副本（一个实际运行的引擎实例）。
type Replica struct {
	ID         int64  `json:"id"`
	Deployment string `json:"deployment"`
	Index      int    `json:"index"` // 副本序号 0..N-1（稳定身份）
	NodeID     string `json:"node_id"`
	GPUIndexes []int  `json:"gpu_indexes"`
	Port       int    `json:"port"`
	Endpoint   string `json:"endpoint"`
	Handle     string `json:"handle"`
	Status     string `json:"status"`
	Restarts   int    `json:"restarts"`
	LastError  string `json:"last_error,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	UpdatedAt  string `json:"updated_at"`
}

// Deployment 部署对象（对外视图）。
type Deployment struct {
	ID        int64         `json:"id"`
	Spec      Spec          `json:"spec"`
	Status    string        `json:"status"`
	Message   string        `json:"message,omitempty"`
	Desired   int           `json:"desired_replicas"`
	Ready     int           `json:"ready_replicas"`
	CreatedAt string        `json:"created_at"`
	UpdatedAt string        `json:"updated_at"`
	Replicas  []Replica     `json:"replicas"`
	Rolling   *RollingState `json:"rolling,omitempty"` // F-D1-05 滚动升级进行中状态（nil=无）
}

// RollingState 滚动升级状态（F-D1-05）。
type RollingState struct {
	OldVersion string `json:"old_version"`
	NewVersion string `json:"new_version"`
	OldDesired int    `json:"old_desired"` // 旧副本 Index 上界（0..OldDesired-1 是旧副本）
}

// Store 部署存储（SQLite；复用主库）。
type Store struct {
	DB    *sql.DB
	NowFn func() time.Time
}

// StartRolling 记录滚动开始（旧版本、新版本、旧副本数上界）。
func (s *Store) StartRolling(name, oldVer, newVer string) error {
	d, err := s.Get(name)
	if err != nil {
		return err
	}
	rs := &RollingState{OldVersion: oldVer, NewVersion: newVer, OldDesired: d.Spec.Replicas}
	b, _ := json.Marshal(rs)
	return s.setCol(name, "rolling_state", string(b))
}

// FinishRolling 滚动收尾：Spec.Version 换新、副本号重排（0..N-1）、清 rolling_state。
// 幽灵行防御（12-19 真机教训）：先清全部副本行再重排——被摘的旧副本行若残留
// （starting/failed 状态），Reconcile 会对它触发健康超时→失败重启，滚动完成后
// 幽灵 Pod 被反复拉起且路由指向失效端点（502）。
func (s *Store) FinishRolling(name, newVer string) error {
	// 先取快照保留 running 副本（必须在删行之前——删行后 Get 拿到空集）
	d, err := s.Get(name)
	if err != nil {
		return err
	}
	kept := make([]Replica, 0, len(d.Replicas))
	for _, rep := range d.Replicas {
		if rep.Status == ReplicaRunning {
			kept = append(kept, rep)
		}
	}
	// 清全部旧行（幽灵行防御）——快照已在手
	if err := s.DeleteReplicasByDeployment(name); err != nil {
		return err
	}
	// 重排写回：全新行（旧 ID 已随删行失效）
	for i := range kept {
		kept[i].ID = 0
		kept[i].Index = i
		kept[i].UpdatedAt = s.now()
		if _, err := s.UpsertReplica(kept[i]); err != nil {
			return err
		}
	}
	if _, err := s.DB.Exec(`UPDATE deployments SET rolling_state='', updated_at=? WHERE name=?`,
		s.now(), name); err != nil {
		return err
	}
	return s.updateSpecVersion(name, newVer)
}

// AbortRolling 清 rolling_state（追加副本已由 Controller 删）。
func (s *Store) AbortRolling(name string) error {
	return s.setCol(name, "rolling_state", "")
}

func (s *Store) setCol(name, col, val string) error {
	// 列名固定白名单（防注入），当前仅 rolling_state
	if col != "rolling_state" {
		return fmt.Errorf("未知列 %s", col)
	}
	_, err := s.DB.Exec(`UPDATE deployments SET `+col+`=?, updated_at=? WHERE name=?`,
		val, s.now(), name)
	return err
}

func (s *Store) updateSpecVersion(name, ver string) error {
	d, err := s.Get(name)
	if err != nil {
		return err
	}
	d.Spec.Version = ver
	return s.UpdateSpec(d.Spec)
}

// UpdateSpec 更新部署 Spec（滚动收尾换版本）。
func (s *Store) UpdateSpec(sp Spec) error {
	b, err := json.Marshal(sp)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`UPDATE deployments SET spec=?, updated_at=? WHERE name=?`,
		string(b), s.now(), sp.Name)
	return err
}

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	s := &Store{DB: db, NowFn: time.Now}
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS deployments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE,
	spec TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	message TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS deployment_autoscale (
	deployment TEXT PRIMARY KEY,
	enabled INTEGER NOT NULL DEFAULT 0,
	min_replicas INTEGER NOT NULL DEFAULT 1,
	max_replicas INTEGER NOT NULL DEFAULT 4,
	queue_depth_high INTEGER NOT NULL DEFAULT 0,
	kv_high REAL NOT NULL DEFAULT 0,
	p99_ms REAL NOT NULL DEFAULT 0,
	queue_low INTEGER NOT NULL DEFAULT 0,
	kv_low REAL NOT NULL DEFAULT 0,
	scale_down_after_s INTEGER NOT NULL DEFAULT 600,
	cooldown_s INTEGER NOT NULL DEFAULT 600,
	updated_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS deployment_usage (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	deployment TEXT NOT NULL,
	replica_idx INTEGER NOT NULL,
	node_id TEXT NOT NULL DEFAULT '',
	gpus INTEGER NOT NULL DEFAULT 1,
	started_at TEXT NOT NULL,
	ended_at TEXT NOT NULL,
	gpu_hours REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_dep_usage_ended ON deployment_usage(ended_at);
CREATE TABLE IF NOT EXISTS deployment_replicas (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	deployment TEXT NOT NULL,
	replica_idx INTEGER NOT NULL,
	node_id TEXT NOT NULL DEFAULT '',
	gpu_indexes TEXT NOT NULL DEFAULT '[]',
	port INTEGER NOT NULL DEFAULT 0,
	endpoint TEXT NOT NULL DEFAULT '',
	handle TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	restarts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	UNIQUE(deployment, replica_idx)
);`); err != nil {
		return nil, err
	}
	// F-D1-05 滚动状态列（幂等迁移：旧库无此列）
	var cols []string
	crows, err := db.Query(`PRAGMA table_info(deployments)`)
	if err == nil {
		for crows.Next() {
			var cid int
			var name, ctype string
			var notnull, pk int
			var dflt any
			if crows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil {
				cols = append(cols, name)
			}
		}
		crows.Close()
	}
	hasRolling := false
	for _, c := range cols {
		if c == "rolling_state" {
			hasRolling = true
		}
	}
	if !hasRolling {
		if _, err := db.Exec(`ALTER TABLE deployments ADD COLUMN rolling_state TEXT NOT NULL DEFAULT ''`); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) now() string {
	fn := s.NowFn
	if fn == nil {
		fn = time.Now
	}
	return fn().UTC().Format(time.RFC3339)
}

// normalizeSpec 校验并补默认值。
func normalizeSpec(sp *Spec) error {
	sp.Name = strings.TrimSpace(sp.Name)
	if sp.Name == "" {
		return fmt.Errorf("name 必填（部署名 = 网关路由名）")
	}
	for i, r := range sp.Name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
		if !ok || (i == 0 && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')) {
			return fmt.Errorf("name 只能由小写字母/数字/-/_/. 组成且首字符为字母或数字: %q", sp.Name)
		}
	}
	if sp.Model == "" || sp.Version == "" {
		return fmt.Errorf("model 与 version 必填（引用 model@version，与模型解耦）")
	}
	if sp.Replicas < 0 {
		return fmt.Errorf("replicas 不能为负（0 = 缩到 0）")
	}
	if sp.Replicas > 64 {
		return fmt.Errorf("replicas 过大（>64）")
	}
	if sp.GPUsPerReplica == 0 {
		sp.GPUsPerReplica = 1
	}
	if sp.GPUsPerReplica < 0 || sp.GPUsPerReplica > 16 {
		return fmt.Errorf("gpus_per_replica 须在 1-16")
	}
	if sp.MaxRestarts == 0 {
		sp.MaxRestarts = 3
	}
	if sp.MaxRestarts < 0 {
		sp.MaxRestarts = 0
	}
	if sp.Engine == "" {
		sp.Engine = "vllm"
	}
	sp.Engine = strings.ToLower(sp.Engine)
	return nil
}

// Create 创建部署（status=pending；副本由 Controller.Reconcile 拉起）。
func (s *Store) Create(spec Spec) (*Deployment, error) {
	if err := normalizeSpec(&spec); err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(spec)
	now := s.now()
	res, err := s.DB.Exec(`INSERT INTO deployments (name, spec, status, message, created_at, updated_at) VALUES (?,?,?,?,?,?)`,
		spec.Name, string(raw), StatusPending, "", now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("部署 %q 已存在（同名冲突；先删除或换名）", spec.Name)
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Deployment{ID: id, Spec: spec, Status: StatusPending, Desired: spec.Replicas, CreatedAt: now, UpdatedAt: now, Replicas: []Replica{}}, nil
}

func scanDeployment(row interface{ Scan(...any) error }) (*Deployment, error) {
	d := &Deployment{}
	var raw, specJSON string
	if err := row.Scan(&d.ID, &d.Spec.Name, &specJSON, &d.Status, &d.Message, &d.CreatedAt, &d.UpdatedAt); err != nil {
		return nil, err
	}
	_ = raw
	_ = json.Unmarshal([]byte(specJSON), &d.Spec)
	d.Desired = d.Spec.Replicas
	d.Replicas = []Replica{}
	return d, nil
}

// Get 查询（含副本列表与就绪数）。
func (s *Store) Get(name string) (*Deployment, error) {
	row := s.DB.QueryRow(`SELECT id, name, spec, status, message, created_at, updated_at FROM deployments WHERE name=?`, name)
	d, err := scanDeployment(row)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("部署 %s 不存在", name)
	}
	if err != nil {
		return nil, err
	}
	rs, err := s.Replicas(name)
	if err != nil {
		return nil, err
	}
	d.Replicas = rs
	// F-D1-05：滚动状态（旧库无列时忽略错误）
	var rsJSON string
	if err := s.DB.QueryRow(`SELECT rolling_state FROM deployments WHERE name=?`, name).Scan(&rsJSON); err == nil && rsJSON != "" {
		st := &RollingState{}
		if json.Unmarshal([]byte(rsJSON), st) == nil && st.OldVersion != "" {
			d.Rolling = st
		}
	}
	for _, r := range rs {
		if r.Status == ReplicaRunning {
			d.Ready++
		}
	}
	return d, nil
}

// List 全部部署（按 id 倒序）。
func (s *Store) List() ([]*Deployment, error) {
	ds, err := s.listBase()
	if err != nil {
		return nil, err
	}
	// F-D1-05：补滚动状态（List 的基础查询不含 rolling_state 列）
	for _, d := range ds {
		var rsJSON string
		if err := s.DB.QueryRow(`SELECT rolling_state FROM deployments WHERE name=?`, d.Spec.Name).Scan(&rsJSON); err == nil && rsJSON != "" {
			st := &RollingState{}
			if json.Unmarshal([]byte(rsJSON), st) == nil && st.OldVersion != "" {
				d.Rolling = st
			}
		}
	}
	return ds, nil
}

func (s *Store) listBase() ([]*Deployment, error) {
	rows, err := s.DB.Query(`SELECT id, name, spec, status, message, created_at, updated_at FROM deployments ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Deployment{}
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, d := range out {
		rs, err := s.Replicas(d.Spec.Name)
		if err != nil {
			return nil, err
		}
		d.Replicas = rs
		for _, r := range rs {
			if r.Status == ReplicaRunning {
				d.Ready++
			}
		}
	}
	return out, nil
}

// SetSpec 更新声明（扩缩容/参数变更）。
func (s *Store) SetSpec(sp Spec) error {
	if err := normalizeSpec(&sp); err != nil {
		return err
	}
	raw, _ := json.Marshal(sp)
	res, err := s.DB.Exec(`UPDATE deployments SET spec=?, updated_at=? WHERE name=?`, string(raw), s.now(), sp.Name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("部署 %s 不存在", sp.Name)
	}
	return nil
}

// SetStatus 更新部署状态与说明。
func (s *Store) SetStatus(name, status, message string) error {
	_, err := s.DB.Exec(`UPDATE deployments SET status=?, message=?, updated_at=? WHERE name=?`,
		status, message, s.now(), name)
	return err
}

// Delete 删除部署行（副本行级联删；运行中副本由 Controller 先停）。
func (s *Store) Delete(name string) error {
	if _, err := s.DB.Exec(`DELETE FROM deployment_replicas WHERE deployment=?`, name); err != nil {
		return err
	}
	res, err := s.DB.Exec(`DELETE FROM deployments WHERE name=?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("部署 %s 不存在", name)
	}
	return nil
}

// Replicas 某部署的副本列表（按序号）。
func (s *Store) Replicas(name string) ([]Replica, error) {
	rows, err := s.DB.Query(`SELECT id, deployment, replica_idx, node_id, gpu_indexes, port, endpoint, handle, status, restarts, last_error, started_at, updated_at
		FROM deployment_replicas WHERE deployment=? ORDER BY replica_idx`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Replica{}
	for rows.Next() {
		var r Replica
		var gpus string
		if err := rows.Scan(&r.ID, &r.Deployment, &r.Index, &r.NodeID, &gpus, &r.Port, &r.Endpoint, &r.Handle,
			&r.Status, &r.Restarts, &r.LastError, &r.StartedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(gpus), &r.GPUIndexes)
		if r.GPUIndexes == nil {
			r.GPUIndexes = []int{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertReplica 按 (deployment, replica_idx) 写入或更新副本。
func (s *Store) UpsertReplica(r Replica) (Replica, error) {
	gpus, _ := json.Marshal(r.GPUIndexes)
	if gpus == nil {
		gpus = []byte("[]")
	}
	now := s.now()
	if r.UpdatedAt == "" {
		r.UpdatedAt = now
	}
	_, err := s.DB.Exec(`INSERT INTO deployment_replicas
		(deployment, replica_idx, node_id, gpu_indexes, port, endpoint, handle, status, restarts, last_error, started_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(deployment, replica_idx) DO UPDATE SET
			node_id=excluded.node_id, gpu_indexes=excluded.gpu_indexes, port=excluded.port, endpoint=excluded.endpoint,
			handle=excluded.handle, status=excluded.status, restarts=excluded.restarts, last_error=excluded.last_error,
			started_at=excluded.started_at, updated_at=excluded.updated_at`,
		r.Deployment, r.Index, r.NodeID, string(gpus), r.Port, r.Endpoint, r.Handle, r.Status, r.Restarts, r.LastError, r.StartedAt, r.UpdatedAt)
	if err != nil {
		return r, err
	}
	if r.ID == 0 {
		_ = s.DB.QueryRow(`SELECT id FROM deployment_replicas WHERE deployment=? AND replica_idx=?`, r.Deployment, r.Index).Scan(&r.ID)
	}
	return r, nil
}

// DeleteReplica 删除副本行（缩容/清理）。
func (s *Store) DeleteReplica(id int64) error {
	_, err := s.DB.Exec(`DELETE FROM deployment_replicas WHERE id=?`, id)
	return err
}

// DeleteReplicasByDeployment 删除某部署全部副本行。
func (s *Store) DeleteReplicasByDeployment(name string) error {
	_, err := s.DB.Exec(`DELETE FROM deployment_replicas WHERE deployment=?`, name)
	return err
}

// GPUHoursRow 卡时统计行（按部署）。
type GPUHoursRow struct {
	Deployment  string  `json:"deployment"`
	ClosedHours float64 `json:"closed_gpu_hours"` // 已结束副本（账本累计）
	LiveHours   float64 `json:"live_gpu_hours"`   // 运行中副本（按当前时刻实时折算）
	TotalHours  float64 `json:"gpu_hours"`        // 合计 GPU·小时
}

// RecordReplicaUsage 记录一个副本从 StartedAt 到 endedAt 的卡时（GPU 数 × 小时）。
// 在副本终止（缩容/删除/重启替换）时由 Controller 调用；StartedAt 为空或时长 ≤0 不记。
func (s *Store) RecordReplicaUsage(r Replica, endedAt time.Time) error {
	if r.StartedAt == "" {
		return nil
	}
	st, err := time.Parse(time.RFC3339, r.StartedAt)
	if err != nil {
		return nil
	}
	h := endedAt.Sub(st).Hours()
	if h <= 0 {
		return nil
	}
	gpus := len(r.GPUIndexes)
	if gpus < 1 {
		gpus = 1
	}
	_, err = s.DB.Exec(`INSERT INTO deployment_usage (deployment, replica_idx, node_id, gpus, started_at, ended_at, gpu_hours)
		VALUES (?,?,?,?,?,?,?)`,
		r.Deployment, r.Index, r.NodeID, gpus, r.StartedAt, endedAt.UTC().Format(time.RFC3339), h*float64(gpus))
	return err
}

// GPUHours 卡时统计：已结束副本（ended_at >= since 的账本行）+ 运行中副本（now - started_at 实时折算）。
// since 为零值 = 全部时间。
func (s *Store) GPUHours(since, now time.Time) ([]GPUHoursRow, error) {
	agg := map[string]*GPUHoursRow{}
	get := func(name string) *GPUHoursRow {
		r, ok := agg[name]
		if !ok {
			r = &GPUHoursRow{Deployment: name}
			agg[name] = r
		}
		return r
	}
	q := `SELECT deployment, COALESCE(SUM(gpu_hours),0) FROM deployment_usage`
	var args []any
	if !since.IsZero() {
		q += ` WHERE ended_at >= ?`
		args = append(args, since.UTC().Format(time.RFC3339))
	}
	q += ` GROUP BY deployment`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name string
		var h float64
		if err := rows.Scan(&name, &h); err != nil {
			rows.Close()
			return nil, err
		}
		get(name).ClosedHours = h
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 运行中/启动中的副本：实时折算（不落账本，终止时才记）
	lrows, err := s.DB.Query(`SELECT deployment, replica_idx, gpu_indexes, started_at FROM deployment_replicas WHERE status IN ('running','starting')`)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var name, gpusRaw, startedAt string
		var idx int
		if err := lrows.Scan(&name, &idx, &gpusRaw, &startedAt); err != nil {
			return nil, err
		}
		st, err := time.Parse(time.RFC3339, startedAt)
		if err != nil {
			continue
		}
		h := now.Sub(st).Hours()
		if h < 0 {
			h = 0
		}
		gpus := strings.Count(gpusRaw, ",") + 1
		if gpusRaw == "[]" || gpusRaw == "" {
			gpus = 1
		}
		get(name).LiveHours += h * float64(gpus)
	}
	out := make([]GPUHoursRow, 0, len(agg))
	for _, r := range agg {
		r.TotalHours = r.ClosedHours + r.LiveHours
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TotalHours > out[j].TotalHours })
	return out, nil
}
