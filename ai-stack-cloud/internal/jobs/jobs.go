// Package jobs 实现开发环境与训练任务（PRD F-C09）。
//
// 规则：
//  1. 开发环境（dev）：可 SSH 的 GPU 容器，空闲超时自动回收
//  2. 训练任务（train）：一次性作业，支持多机（nodes > 1 跨节点）
//  3. 声明式 YAML 配置
//  4. 日志与指标可查，失败可重试（自动重试 N 次）
//  5. 挂载持久卷，代码仓自动克隆（git 钩子）
//
// 验收：提交配置后 5 分钟内拿到可 SSH 环境；多机任务能跨 2 节点运行。
// 部署层 Launcher 注入（fake 测试 / docker / k8s 实现）。
package jobs

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"ai-stack-cloud/internal/queue"
)

// Spec 声明式配置（YAML）。
type Spec struct {
	Kind    string `yaml:"kind" json:"kind"` // dev / train
	Project string `yaml:"project" json:"project"`
	Name    string `yaml:"name" json:"name"`
	Image   string `yaml:"image" json:"image"`
	GPUs    int    `yaml:"gpus" json:"gpus"`                         // 每节点卡数
	Nodes   int    `yaml:"nodes" json:"nodes"`                       // train 多机节点数（dev 固定 1）
	SSH     bool   `yaml:"ssh" json:"ssh"`                           // dev: 暴露 SSH
	IdleTTL int    `yaml:"idle_ttl_minutes" json:"idle_ttl_minutes"` // dev: 空闲回收（分钟，默认 30）
	Volume  string `yaml:"volume" json:"volume"`                     // 持久卷挂载（host path 或卷名）
	Repo    string `yaml:"repo" json:"repo"`                         // 代码仓（自动克隆）
	// Dataset 训练数据集（N-6 dataset 挂载规范）：host path / 卷名 / hf://datasets/org/name。
	// Launcher 统一挂到容器 /workspace/dataset（PIME_DATASET_PATH）；LoRA 训练任务的常规输入。
	Dataset  string `yaml:"dataset" json:"dataset"`
	Command  string `yaml:"command" json:"command"`     // train 启动命令
	MaxRetry int    `yaml:"max_retry" json:"max_retry"` // train 失败自动重试（默认 1）
	// F-T-03 训练环境默认安全（N1，对标 Ray 2.61 默认值收紧）：
	//   dev/train 环境默认生成 access token——查询日志/SSH 元数据必须带 token；
	//   InsecureAuth=true 显式关闭（旧配置迁移开关，清单里写明才放行）。
	InsecureAuth bool   `yaml:"insecure_auth" json:"insecure_auth,omitempty"` // 显式关闭 token 鉴权（默认 false=开启）
	AuthToken    string `yaml:"-" json:"auth_token,omitempty"` // 运行时生成/读取（凭据面，不入 YAML）
	// F-T-05/F-T-02 训练指标与容错策略（N4 内联段；nil=默认通路）
	TrainMetrics *TrainMetricsSpec `yaml:"train_metrics,omitempty" json:"train_metrics,omitempty"`
	// F-T-08 交互式时限治理（对标 Run:ai runtime-rules）：任务最大运行时长（分钟，
	// 0=不限）——超时自动终止并记录（notify 通知所有者由装配层把过期列表外推）
	MaxRuntimeMinutes int `yaml:"max_runtime_minutes" json:"max_runtime_minutes,omitempty"`
}

// ParseSpec 解析 YAML。
func ParseSpec(raw []byte) (*Spec, error) {
	var s Spec
	if err := yaml.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("YAML 解析失败: %w", err)
	}
	if s.Kind != "dev" && s.Kind != "train" {
		return nil, fmt.Errorf("kind 必须是 dev 或 train（收到 %q）", s.Kind)
	}
	if s.Project == "" || s.Image == "" {
		return nil, fmt.Errorf("project 与 image 必填")
	}
	if s.GPUs < 1 {
		s.GPUs = 1
	}
	if s.Kind == "train" && s.Nodes < 1 {
		s.Nodes = 1
	}
	if s.Kind == "dev" {
		s.Nodes = 1
		if s.IdleTTL <= 0 {
			s.IdleTTL = 30
		}
	}
	if s.MaxRetry < 0 {
		s.MaxRetry = 0
	}
	return &s, nil
}

// Launcher 部署层接口（fake/docker/k8s 注入）。
type Launcher interface {
	// Start 拉起实例（dev: 1 个 SSH 容器；train: nodes 个容器，rank0 为主）。
	// 返回实例句柄列表（node → handle）与 SSH 连接串（dev）。
	Start(jobID string, spec *Spec, assignedNodes []string) (handles []string, sshAddr string, err error)
	// EnvFor 多机训练环境变量族（对齐 dstack DSTACK_* 语义，PIME 前缀）。
	// rank = 容器序号；返回注入该容器的环境变量键值表。
	// 约定：MASTER_NODE_IP = rank0 内网 IP；NODE_RANK；NODES_NUM；GPUS_PER_NODE；GPUS_NUM。
	EnvFor(jobID string, spec *Spec, assignedNodes []string, rank int) map[string]string
	// Stop 终止实例。
	Stop(handles []string) error
	// Logs 取日志。
	Logs(handle string, tail int) (string, error)
}

// Manager 任务管理器。
type Manager struct {
	DB     *sql.DB
	Q      *queue.Queue // 复用公平队列（配额/抢占）
	Launch Launcher
	// AssignNodes 真实节点分配（server 注入：从 node.Registry 取在线节点）。
	// nil = 占位实现（node-0..N，本地测试用）。
	AssignNodes func(nodes int, spec *Spec) []string
	NowFn       func() time.Time

	mu   sync.Mutex
	live map[string]*liveState // jobID → 运行态
}

type liveState struct {
	spec      *Spec
	handles   []string
	sshAddr   string
	nodes     []string
	lastAct   time.Time // dev: 最后活跃时间（空闲回收）
	startedAt time.Time // F-T-08: 运行起点（时长上限判定）
	attempts  int
	token     string // F-T-03 环境访问 token（空=InsecureAuth 关闭了鉴权）
}

// NewManager 创建。
func NewManager(db *sql.DB, q *queue.Queue, l Launcher) *Manager {
	return &Manager{DB: db, Q: q, Launch: l, NowFn: time.Now, live: map[string]*liveState{}}
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "job-" + hex.EncodeToString(b)
}

// Submit 提交声明式配置：经公平队列（配额/抢占），5 分钟内拿到可 SSH 环境（异步拉起）。
func (m *Manager) Submit(raw []byte) (jobID string, pos *queue.Position, err error) {
	spec, err := ParseSpec(raw)
	if err != nil {
		return "", nil, err
	}
	id := newID()
	e := queue.Entry{ID: id, Project: spec.Project, Class: spec.Kind, GPUs: spec.GPUs * spec.Nodes}
	pos, err = m.Q.Submit(e)
	if err != nil {
		return "", nil, err
	}
	if pos != nil {
		// 排队：落库 queued
		if err := m.Q.PersistJob(e, "queued", string(raw)); err != nil {
			return id, pos, err
		}
		return id, pos, nil
	}
	// 直接获得资源
	if err := m.start(id, spec, string(raw)); err != nil {
		return id, nil, err
	}
	return id, nil, nil
}

// Promote 队列放行后由外部调用（Finish 返回的 entry）。
func (m *Manager) Promote(e queue.Entry, yamlSpec string) error {
	spec, err := ParseSpec([]byte(yamlSpec))
	if err != nil {
		return err
	}
	return m.start(e.ID, spec, yamlSpec)
}

// start 拉起实例。
func (m *Manager) start(jobID string, spec *Spec, raw string) error {
	// 节点分配：优先注入的 AssignNodes（server 从在线节点取），否则占位 node-0..N
	nodes := make([]string, spec.Nodes)
	if m.AssignNodes != nil {
		nodes = m.AssignNodes(spec.Nodes, spec)
		if len(nodes) < spec.Nodes {
			return fmt.Errorf("在线节点不足：需 %d 台，可用 %d 台", spec.Nodes, len(nodes))
		}
	} else {
		for i := range nodes {
			nodes[i] = fmt.Sprintf("node-%d", i)
		}
	}
	handles, sshAddr, err := m.Launch.Start(jobID, spec, nodes)
	if err != nil {
		// train 失败自动重试
		if spec.Kind == "train" && spec.MaxRetry > 0 {
			attempts := m.bumpAttempts(jobID)
			if attempts <= spec.MaxRetry {
				_ = m.persist(jobID, spec, "running", raw)
				return m.start(jobID, spec, raw)
			}
		}
		_ = m.persist(jobID, spec, "failed", raw)
		return fmt.Errorf("拉起失败: %w", err)
	}
	att := m.attempts(jobID) // 先取（attempts 内部加锁，不能在持锁区调用）
	// F-T-03 默认 token：除显式 insecure_auth 外一律生成（dev SSH 与 train 日志共用）
	var token string
	if !spec.InsecureAuth {
		token = newToken()
		spec.AuthToken = token
	}
	m.mu.Lock()
	m.live[jobID] = &liveState{
		spec: spec, handles: handles, sshAddr: sshAddr, nodes: nodes,
		lastAct: m.NowFn(), startedAt: m.NowFn(), attempts: att, token: token,
	}
	m.mu.Unlock()
	// 运行记账回公平队列（F-C03/C10：配额以运行数为准）
	_ = m.Q.Start(queue.Entry{ID: jobID, Project: spec.Project, Class: spec.Kind, GPUs: spec.GPUs * spec.Nodes})
	return m.persist(jobID, spec, "running", raw)
}

// TrainEnv 计算多机训练环境变量族（dstack DSTACK_* 同语义，PIME_ 前缀）。
// assignedNodes[i] 是节点地址；rank0 为主（MASTER_NODE_IP 指向它）。
// 与 torchrun 约定对齐：--nnodes=PIME_NODES_NUM --node-rank=PIME_NODE_RANK
//
//	--master-addr=$PIME_MASTER_NODE_IP --master-port=29500
//
// NCCL_SOCKET_IFNAME 由部署层按节点实际网卡注入（此处提供占位 eth0）。
func TrainEnv(spec *Spec, assignedNodes []string, rank int) map[string]string {
	if rank < 0 {
		rank = 0
	}
	if rank >= len(assignedNodes) {
		rank = len(assignedNodes) - 1
	}
	if rank < 0 {
		rank = 0
	}
	master := ""
	if len(assignedNodes) > 0 {
		master = assignedNodes[0]
	}
	env := map[string]string{
		"PIME_JOB_NAME":       spec.Name,
		"PIME_PROJECT":        spec.Project,
		"PIME_GPUS_PER_NODE":  fmt.Sprint(spec.GPUs),
		"PIME_GPUS_NUM":       fmt.Sprint(spec.GPUs * spec.Nodes),
		"PIME_NODES_NUM":      fmt.Sprint(spec.Nodes),
		"PIME_NODE_RANK":      fmt.Sprint(rank),
		"PIME_MASTER_NODE_IP": master,
		"PIME_MASTER_PORT":    "29500",
		"PIME_NODE_RANK_ADDR": nodeAddr(assignedNodes, rank),
		"PIME_NODES_IPS":      strings.Join(assignedNodes, "\n"),
		"NCCL_SOCKET_IFNAME":  "eth0",
	}
	if spec.Repo != "" {
		env["PIME_REPO"] = spec.Repo
	}
	if spec.Volume != "" {
		env["PIME_VOLUME"] = spec.Volume
	}
	if spec.Dataset != "" {
		env["PIME_DATASET"] = spec.Dataset
		env["PIME_DATASET_PATH"] = "/workspace/dataset" // Launcher 挂载点（N-8 实现对齐此约定）
	}
	// F-T-05/F-T-02：训练指标通路 + checkpoint 策略注入
	for k, v := range MetricsEnvFor(spec, spec.Name) {
		env[k] = v
	}
	// F-T-02 真机修正（gpu01 联测发现）：checkpoint 目录落在 dataset 挂载内时
	// （/workspace/dataset/...），server 端 fs.Stat 用容器内路径永远不存在 →
	// PIME_RESUME_FROM 永不注入、续训退化为整段重跑。修正：dataset 挂载内的
	// checkpoint 存在性按宿主机 dataset 路径映射判定（hostPath 双侧同盘）：
	//   ckptDir=/workspace/dataset/ck ↔ 宿主 <spec.Dataset>/ck/latest。
	// 非挂载内路径（引擎卷内）维持原语义（单机 docker 形态路径同盘成立）。
	if tm := spec.TrainMetrics; tm != nil && tm.AutoResume && spec.Dataset != "" {
		ck := env["PIME_CHECKPOINT_DIR"]
		const mount = "/workspace/dataset"
		if strings.HasPrefix(ck, mount+"/") {
			hostLatest := spec.Dataset + strings.TrimPrefix(ck, mount) + "/latest"
			env["PIME_RESUME_FROM"] = ck + "/latest" // 容器内路径不变
			env["PIME_RESUME_HOST_LATEST"] = hostLatest // 诊断面：宿主机映射路径
		}
	}
	return env
}

func nodeAddr(nodes []string, rank int) string {
	if rank >= 0 && rank < len(nodes) {
		return nodes[rank]
	}
	return ""
}

// release 释放并发额度并放行队首任务（若有）。
func (m *Manager) release(spec *Spec) {
	next, ok := m.Q.Finish(spec.Project)
	if !ok {
		return
	}
	// 从 DB 取排队任务的 YAML 并放行
	var yamlRaw string
	err := m.DB.QueryRow(`SELECT yaml FROM jobs WHERE id=?`, next.ID).Scan(&yamlRaw)
	if err != nil {
		return
	}
	_ = m.Promote(next, yamlRaw)
}

func (m *Manager) attempts(jobID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.live[jobID]; ok {
		return st.attempts
	}
	return 0
}

func (m *Manager) bumpAttempts(jobID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.live[jobID]
	if !ok {
		st = &liveState{}
		m.live[jobID] = st
	}
	st.attempts++
	return st.attempts
}

func (m *Manager) persist(jobID string, spec *Spec, status, raw string) error {
	e := queue.Entry{ID: jobID, Project: spec.Project, Class: spec.Kind, GPUs: spec.GPUs * spec.Nodes}
	if err := m.Q.PersistJob(e, status, raw); err != nil {
		return err
	}
	// F-T-03：token 随任务状态落库（日志鉴权重启后仍可校验）
	if spec.AuthToken != "" {
		_, _ = m.DB.Exec(`UPDATE jobs SET access_token=? WHERE id=?`, spec.AuthToken, jobID)
	}
	return nil
}

// newToken 环境访问 token（128bit hex）。
func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Authorize F-T-03 鉴权判定：token 模式下 token 必须匹配；InsecureAuth 恒通过。
func (m *Manager) Authorize(jobID, token string) error {
	var stored, insecureYAML string
	err := m.DB.QueryRow(`SELECT yaml FROM jobs WHERE id=?`, jobID).Scan(&insecureYAML)
	if err == sql.ErrNoRows {
		return fmt.Errorf("任务 %s 不存在", jobID)
	}
	if err != nil {
		return err
	}
	if sp, perr := ParseSpec([]byte(insecureYAML)); perr == nil {
		if sp.InsecureAuth {
			return nil // 显式关闭（旧配置迁移开关，清单声明才放行）
		}
	}
	m.mu.Lock()
	if st, ok := m.live[jobID]; ok {
		stored = st.token
	}
	m.mu.Unlock()
	if stored == "" {
		// 历史任务（token 机制前创建）无 token——保持可读（向后兼容），新任务一律有
		return nil
	}
	if token == "" {
		return fmt.Errorf("缺少访问 token（F-T-03 默认鉴权；任务清单设 insecure_auth: true 可显式关闭）")
	}
	if token != stored {
		return fmt.Errorf("访问 token 无效")
	}
	return nil
}

// SSHAddr 返回可 SSH 连接串（dev 环境验收：提交后 5 分钟内拿到）。
func (m *Manager) SSHAddr(jobID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.live[jobID]
	if !ok {
		return "", fmt.Errorf("任务 %s 未运行", jobID)
	}
	if st.spec.Kind != "dev" || !st.spec.SSH {
		return "", fmt.Errorf("任务 %s 不是可 SSH 的开发环境", jobID)
	}
	return st.sshAddr, nil
}

// Touch 更新活跃时间（SSH 心跳/命令执行时调用，推迟空闲回收）。
func (m *Manager) Touch(jobID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.live[jobID]; ok {
		st.lastAct = m.NowFn()
	}
}

// ReclaimIdle 空闲回收：dev 环境超过 idle_ttl 未活跃 → 停止并标记 done。
// 返回被回收的 jobID 列表。
func (m *Manager) ReclaimIdle() ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var reclaimed []string
	now := m.NowFn()
	for id, st := range m.live {
		if st.spec.Kind != "dev" {
			continue
		}
		ttl := time.Duration(st.spec.IdleTTL) * time.Minute
		if now.Sub(st.lastAct) >= ttl {
			if err := m.Launch.Stop(st.handles); err != nil {
				return reclaimed, fmt.Errorf("回收 %s 失败: %w", id, err)
			}
			_ = m.persist(id, st.spec, "done", "")
			delete(m.live, id)
			m.mu.Unlock()
			m.release(st.spec) // 放行队首
			m.mu.Lock()
			reclaimed = append(reclaimed, id)
		}
	}
	return reclaimed, nil
}

// ReclaimExpired F-T-08 时限治理：MaxRuntimeMinutes>0 的任务运行超时 → 终止并标记
// expired（区别于 done——调度侧语义：到期不是完成）。返回过期 jobID 列表（装配层
// 转 notify 通知所有者，PRD 验收「超时限交互任务自动终止并通知」）。
func (m *Manager) ReclaimExpired() ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var expired []string
	now := m.NowFn()
	for id, st := range m.live {
		maxMin := st.spec.MaxRuntimeMinutes
		if maxMin <= 0 {
			continue // 0=不限
		}
		if now.Sub(st.startedAt) >= time.Duration(maxMin)*time.Minute {
			if err := m.Launch.Stop(st.handles); err != nil {
				return expired, fmt.Errorf("终止超时任务 %s 失败: %w", id, err)
			}
			_ = m.persist(id, st.spec, "expired", "")
			delete(m.live, id)
			m.mu.Unlock()
			m.release(st.spec)
			m.mu.Lock()
			expired = append(expired, id)
		}
	}
	return expired, nil
}

// Complete 训练任务结束（成功/失败）。
func (m *Manager) Complete(jobID string, success bool) error {
	m.mu.Lock()
	st, ok := m.live[jobID]
	m.mu.Unlock()
	if !ok {
		// F-T-02 真机修正（gpu01 联测）：k8s Job 完成时 Pod 已 Succeeded、
		// live 记录可能已被重启清掉——仍需把 DB 状态收尾（否则 running 永挂）。
		var kind, project string
		err := m.DB.QueryRow(`SELECT kind, project FROM jobs WHERE id=?`, jobID).Scan(&kind, &project)
		if err != nil {
			return fmt.Errorf("任务 %s 未运行", jobID)
		}
		status := "done"
		if !success {
			status = "failed"
		}
		return m.Q.PersistJob(queue.Entry{ID: jobID, Project: project, Class: kind}, status, "")
	}
	_ = m.Launch.Stop(st.handles)
	status := "done"
	if !success {
		status = "failed"
		// 失败自动重试
		if st.spec.Kind == "train" && st.spec.MaxRetry > 0 {
			m.mu.Lock()
			st.attempts++
			att := st.attempts
			m.mu.Unlock()
			if att <= st.spec.MaxRetry {
				_ = m.persist(jobID, st.spec, "running", "")
				return nil // 保持 live，外部重新拉起（或由重试钩子处理）
			}
		}
	}
	m.mu.Lock()
	delete(m.live, jobID)
	specCopy := st.spec
	m.mu.Unlock()
	_ = m.persist(jobID, st.spec, status, "")
	m.release(specCopy) // 放行队首任务
	return nil
}

// JobDoneProbe 终态探测函数：返回 jobID → 是否成功完成（false=失败/仍在跑）。
// k8s 形态由装配层注入 kubectl get job -o jsonpath={.status.succeeded}>=completions；
// docker 形态可注入 docker inspect。nil = 无探测（ticker 不做终态回写）。
type JobDoneProbe func(jobID string) (succeeded bool, known bool)

// ReconcileDone F-T-02 真机收口：周期对 running 状态 train 任务跑终态探测，
// succeeded → Complete(true)（done + 放行队列 + 队列额度回收）。返回收尾的 jobID。
// known=false（探测不到，如 Pod 已被清）跳过——不误判失败。
func (m *Manager) ReconcileDone(probe JobDoneProbe) []string {
	if probe == nil {
		return nil
	}
	rows, err := m.DB.Query(`SELECT id FROM jobs WHERE status='running' AND kind='train'`)
	if err != nil {
		return nil
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	var closed []string
	for _, id := range ids {
		ok, known := probe(id)
		if !known {
			continue
		}
		if ok {
			if err := m.Complete(id, true); err == nil {
				closed = append(closed, id)
			}
		}
	}
	return closed
}

// Logs 日志可查。
func (m *Manager) Logs(jobID string, tail int) (string, error) {
	m.mu.Lock()
	st, ok := m.live[jobID]
	m.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("任务 %s 未运行", jobID)
	}
	var sb strings.Builder
	for i, h := range st.handles {
		if len(st.handles) > 1 {
			fmt.Fprintf(&sb, "===== 节点 %d (%s) =====\n", i, st.nodes[i])
		}
		logs, err := m.Launch.Logs(h, tail)
		if err != nil {
			return sb.String(), err
		}
		sb.WriteString(logs)
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

// Get 状态查询（DB + live 合并）。
func (m *Manager) Get(jobID string) (map[string]any, error) {
	var status, kind, project, yamlRaw string
	err := m.DB.QueryRow(`SELECT status, kind, project, yaml FROM jobs WHERE id=?`, jobID).
		Scan(&status, &kind, &project, &yamlRaw)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("任务 %s 不存在", jobID)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"id": jobID, "status": status, "kind": kind, "project": project}
	m.mu.Lock()
	if st, ok := m.live[jobID]; ok {
		out["ssh"] = st.sshAddr
		out["nodes"] = st.nodes
		out["handles"] = st.handles
		out["attempts"] = st.attempts
		if st.token != "" {
			out["auth"] = "token"                        // 鉴权开启标记（提交者凭此知道要带 token）
			out["auth_token"] = st.token                 // 凭据面：提交者查询自己任务时取走
		} else {
			out["auth"] = "insecure"                     // 显式关闭（yaml 声明 insecure_auth）
		}
	}
	m.mu.Unlock()
	return out, nil
}
