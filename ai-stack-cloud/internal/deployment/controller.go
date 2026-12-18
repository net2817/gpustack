package deployment

// controller.go：Deployment 控制器（Reconciler）。
//
// 每次 Reconcile（默认 5s 一次）对每个 Deployment 做一次收敛：
//  1. 期望副本数 vs 现有副本：缺 → 调度（sched.Scheduler）+ 拉起（ReplicaLauncher）；
//     多 → 终止多余副本并释放端口
//  2. 健康收敛：starting → running（探活通过）/ failed（超时）；
//     running → failed（探活失败）
//  3. 失败重启：failed 副本按指数退避（1s,2s,4s…≤60s）重新调度拉起，
//     restarts 超过 MaxRestarts → 副本终态 failed，部署汇总为 degraded/failed
//  4. 路由同步：running 副本 endpoint → 网关路由（路由名 = Deployment 名）；
//     无 running 副本 → 删除路由（缩到 0 不接流量）
//  5. 部署状态机：pending / deploying / running / degraded / failed / stopped

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"ai-stack-cloud/internal/modelctl"
	"ai-stack-cloud/internal/sched"
)

// RouteTarget 网关路由目标（与 cloudgw.Target 同构，避免包依赖）。
type RouteTarget struct {
	Model  string `json:"model"`
	Weight int    `json:"weight"`
	URL    string `json:"url"`
	Role   string `json:"role,omitempty"` // F-I-03：prefill/decode（空=默认池）
}

// ReplicaSpec 副本拉起参数（ReplicaLauncher 输入）。
type ReplicaSpec struct {
	Deployment     string
	Index          int
	ModelPath      string // 模型权重目录（modelctl 池路径；容器内同路径挂载）
	Engine         string // vllm / sglang / llamacpp
	Image          string // 覆盖镜像（空 = 引擎默认）
	Port           int    // 节点上暴露端口（容器内统一 8000）
	GPUsPerReplica int
	GPUIndexes     []int
	CtxLen         int
	GpuMemUtil     float64
	ExtraArgs      []string
	NodeID         string // 节点注册表 ID（k8s nodeSelector kubernetes.io/hostname；docker 不用）
	NodeHost       string // 节点可达主机名/地址（端点 URL、docker DOCKER_HOST=ssh://）
}

// ReplicaLauncher 副本生命周期（docker / k8s / fake 注入）。
type ReplicaLauncher interface {
	Start(spec ReplicaSpec) (handle string, err error)
	Stop(handle string) error
}

// Controller 部署控制器。
type Controller struct {
	Store    *Store
	Sched    *sched.Scheduler
	Repo     *modelctl.Repo
	Launcher ReplicaLauncher
	// Prober 副本健康探测（nil = 不探测：Start 成功即 running）
	Prober func(endpoint string) bool
	// SetRoute 同步网关路由（nil = 网关未配置，不同步）
	SetRoute func(route string, targets []RouteTarget) error
	// NowFn 时钟注入（测试）
	NowFn func() time.Time
	// Backoff 失败重启退避基数（默认 1s；指数 2^restarts，封顶 60s）
	Backoff time.Duration
	// StartTimeout starting 副本最长等待健康的时间（默认 300s；vLLM 冷启动 0.5B 约 30-60s，7B 约 2-3min）
	StartTimeout time.Duration
	// Logf 日志（nil = 不打印）
	Logf func(format string, args ...any)

	mu sync.Mutex
}

func (c *Controller) now() time.Time {
	if c.NowFn != nil {
		return c.NowFn()
	}
	return time.Now()
}

func (c *Controller) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c *Controller) backoff(restarts int) time.Duration {
	base := c.Backoff
	if base <= 0 {
		base = time.Second
	}
	d := base
	for i := 0; i < restarts && d < 60*time.Second; i++ {
		d *= 2
	}
	if d > 60*time.Second {
		d = 60 * time.Second
	}
	return d
}

func (c *Controller) startTimeout() time.Duration {
	if c.StartTimeout > 0 {
		return c.StartTimeout
	}
	return 300 * time.Second
}

// startTimeoutFor 部署级启动窗口（F-D1-02 清单 deploy.start_timeout_s 覆盖全局默认；
// 慢节点/大模型冷启动在清单声明，不改服务端全局配置）。
func (c *Controller) startTimeoutFor(spec *Spec) time.Duration {
	if spec != nil && spec.StartTimeoutS > 0 {
		return time.Duration(spec.StartTimeoutS) * time.Second
	}
	return c.startTimeout()
}

// DefaultProbe 默认健康探测：GET <endpoint>/v1/models 返回 200。
func DefaultProbe(endpoint string) bool {
	cl := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := cl.Get(endpoint + "/v1/models")
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode == 200
}

// Reconcile 全量收敛一遍（幂等；可安全重复调用）。
func (c *Controller) Reconcile() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	deps, err := c.Store.List()
	if err != nil {
		return err
	}
	for _, d := range deps {
		if err := c.reconcileOne(d); err != nil {
			c.logf("[deployment] %s 收敛失败: %v", d.Spec.Name, err)
		}
	}
	return nil
}

// reconcileOne 单部署收敛（调用方持 c.mu）。
func (c *Controller) reconcileOne(d *Deployment) error {
	name := d.Spec.Name
	desired := d.Spec.Replicas
	now := c.now()
	nowStr := now.UTC().Format(time.RFC3339)

	replicas := d.Replicas
	// 过滤 active（非 terminated）
	active := make([]Replica, 0, len(replicas))
	for _, r := range replicas {
		if r.Status != ReplicaTerminated {
			active = append(active, r)
		}
	}

	// 0) 缩到 0 / 停止：终止全部副本、删路由
	if desired == 0 {
		for _, r := range active {
			c.stopReplica(&r)
		}
		if len(active) > 0 || d.Status != StatusStopped {
			_ = c.Store.DeleteReplicasByDeployment(name)
			c.syncRoute(name, nil)
		}
		return c.Store.SetStatus(name, StatusStopped, "期望副本数=0")
	}

	// 1) 缩容：active > desired → 终止序号最大的多余副本
	// （F-D1-05 滚动中豁免：追加的新版本副本 Index>=OldDesired 由 RollingStep 管理，
	//   Reconcile 缩容会把它们当多余杀掉，导致滚动永远无法推进）
	if len(active) > desired && d.Rolling == nil {
		// 按 Index 降序，终止多余的
		for i := len(active) - 1; i >= 0 && len(active) > desired; i-- {
			if active[i].Index >= desired {
				c.stopReplica(&active[i])
				_ = c.Store.DeleteReplica(active[i].ID)
				active = append(active[:i], active[i+1:]...)
			}
		}
	}

	// 2) 健康收敛：starting / running / failed
	usedIdx := map[int]bool{}
	for i := range active {
		usedIdx[active[i].Index] = true
	}
	var lastReject string
	for i := range active {
		r := &active[i]
		switch r.Status {
		case ReplicaStarting:
			if c.Prober == nil || c.Prober(r.Endpoint) {
				r.Status = ReplicaRunning
				r.LastError = ""
				r.UpdatedAt = nowStr
				_, _ = c.Store.UpsertReplica(*r)
			} else if elapsed(r.StartedAt, now) > c.startTimeoutFor(&d.Spec) {
				r.Status = ReplicaFailed
				r.LastError = fmt.Sprintf("启动超时（%s 内未通过健康检查）", c.startTimeoutFor(&d.Spec))
				r.UpdatedAt = nowStr
				_, _ = c.Store.UpsertReplica(*r)
			}
		case ReplicaRunning:
			if c.Prober != nil && !c.Prober(r.Endpoint) {
				r.Status = ReplicaFailed
				r.LastError = "健康检查失败"
				r.UpdatedAt = nowStr
				_, _ = c.Store.UpsertReplica(*r)
			}
		case ReplicaFailed:
			// 失败重启：退避到期且未超最大重启次数 → 停止旧实例、重新调度拉起
			if r.Restarts >= d.Spec.MaxRestarts {
				break
			}
			if now.Sub(parseTS(r.UpdatedAt)) < c.backoff(r.Restarts) {
				break
			}
			c.stopHandle(r)
			// 旧实例卡时入账（失败重启是同一副本号的新实例）
			if r.StartedAt != "" && c.Store != nil {
				if err := c.Store.RecordReplicaUsage(*r, now); err != nil {
					c.logf("[deployment] 卡时记录失败 %s#%d: %v", r.Deployment, r.Index, err)
				}
			}
			// 释放旧端口（重启会重新调度；不释放会每次重启泄漏一个 port_alloc）
			if c.Sched != nil && r.NodeID != "" && r.Port > 0 {
				_ = c.Sched.ReleasePort(r.NodeID, r.Port)
			}
			nr, rej := c.scheduleAndStart(d, r.Index)
			if rej != "" {
				lastReject = rej
				r.LastError = "重启调度失败: " + rej
				r.UpdatedAt = nowStr
				_, _ = c.Store.UpsertReplica(*r)
				break
			}
			nr.Restarts = r.Restarts + 1
			nr.StartedAt = nowStr
			nr.UpdatedAt = nowStr
			*r = nr
			_, _ = c.Store.UpsertReplica(*r)
			c.logf("[deployment] %s 副本 #%d 失败重启（第 %d 次）→ %s %s", name, r.Index, r.Restarts, r.NodeID, r.Endpoint)
		}
	}

	// 3) 扩容：缺的副本号（0..desired-1）逐个调度 + 拉起
	// （F-D1-05 滚动中豁免：追加副本由 RollingStep 管，Reconcile 扩容会把刚摘掉的
	//   旧副本号立即重新拉起，导致滚动永远摘不干净）
	skipScaleUp := d.Rolling != nil
	existing := map[int]bool{}
	for _, r := range active {
		existing[r.Index] = true
	}
	for idx := 0; !skipScaleUp && idx < desired; idx++ {
		if existing[idx] {
			continue
		}
		nr, rej := c.scheduleAndStart(d, idx)
		if rej != "" {
			lastReject = rej
			break // 资源不足：本轮不再尝试更多副本，下轮再试
		}
		nr.StartedAt = nowStr
		nr.UpdatedAt = nowStr
		active = append(active, nr)
		_, _ = c.Store.UpsertReplica(nr)
		c.logf("[deployment] %s 副本 #%d 已拉起 → %s %s（%s）", name, nr.Index, nr.NodeID, nr.Endpoint, nr.Handle)
	}

	// 4) 汇总部署状态
	running, starting, failed, pending := 0, 0, 0, 0
	for _, r := range active {
		switch r.Status {
		case ReplicaRunning:
			running++
		case ReplicaStarting:
			starting++
		case ReplicaFailed:
			failed++
		default:
			pending++
		}
	}
	status, msg := StatusPending, ""
	switch {
	case running == desired:
		status, msg = StatusRunning, ""
	case starting > 0 || pending > 0:
		status, msg = StatusDeploying, ""
		if lastReject != "" {
			msg = lastReject
		}
	case running > 0:
		status = StatusDegraded
		msg = fmt.Sprintf("%d/%d 副本就绪", running, desired)
	case failed >= desired:
		status = StatusFailed
		for _, r := range active {
			if r.LastError != "" {
				msg = r.LastError
				break
			}
		}
	default:
		status, msg = StatusPending, lastReject
	}
	if status == StatusRunning {
		msg = ""
	}
	// 只有状态/说明变化才写库（减少无意义写）
	if status != d.Status || msg != d.Message {
		_ = c.Store.SetStatus(name, status, msg)
	}

	// 5) 路由同步：running 副本 endpoint → 网关路由（无 running → 删路由）
	targets := make([]RouteTarget, 0, running)
	for _, r := range active {
		if r.Status == ReplicaRunning && r.Endpoint != "" {
			targets = append(targets, RouteTarget{Model: name, Weight: 100, URL: r.Endpoint, Role: d.Spec.Role})
		}
	}
	c.syncRoute(name, targets)
	return nil
}

// scheduleAndStart 调度一个副本并拉起。返回副本（status=starting/failed）或拒绝原因。
func (c *Controller) scheduleAndStart(d *Deployment, idx int) (Replica, string) {
	name := d.Spec.Name
	sp := d.Spec
	// 模型元数据（显存估算 + 权重路径）；模型未就绪 → 拒绝
	var shape sched.ModelShape
	modelPath := ""
	engine := sp.Engine
	if c.Repo != nil {
		m, err := c.Repo.Get(sp.Model, sp.Version)
		if err != nil {
			return Replica{}, fmt.Sprintf("模型 %s@%s 不存在: %v", sp.Model, sp.Version, err)
		}
		if m.Status != modelctl.StatusReady {
			return Replica{}, fmt.Sprintf("模型 %s@%s 状态 %s（未就绪，等待预下载完成）", sp.Model, sp.Version, m.Status)
		}
		shape = sched.ModelShape{ParamsB: m.ParamsB, Bits: m.Bits, CtxLen: m.CtxLen}
		modelPath = filepath.Join(c.Repo.PoolDir, sp.Model, sp.Version)
		// F-D1-03 变体部署：version 是变体名（int8/fp8/awq...）时，变体行是登记记录
		// （无独立权重目录），权重加载用主版本目录；显存按变体 Bits 分算（shape.Bits 已是变体值）；
		// vLLM 在线量化变体自动追加 --quantization（预量化型变体 int4/fp4 无引擎参数，跳过）。
		if modelctl.IsVariantVersion(sp.Version) {
			// 主版本：找该模型非变体的最新 ready 版本目录
			baseVer, err := c.Repo.BaseVersion(sp.Model)
			if err != nil {
				return Replica{}, fmt.Sprintf("变体 %s@%s 的主版本不存在: %v", sp.Model, sp.Version, err)
			}
			modelPath = filepath.Join(c.Repo.PoolDir, sp.Model, baseVer)
			if q := modelctl.QuantizationArg(sp.Version); q != "" {
				rs2 := sp.ExtraArgs
				sp.ExtraArgs = append(rs2, "--quantization", q)
			}
		}
		if engine == "" || engine == "vllm" && m.Engine != "" {
			if sp.Engine == "" || sp.Engine == "vllm" {
				engine = m.Engine
			}
		}
	}
	if engine == "" {
		engine = "vllm"
	}
	ctxLen := sp.CtxLen
	if ctxLen <= 0 {
		ctxLen = shape.CtxLen
	}
	if ctxLen <= 0 {
		ctxLen = 4096
	}
	shape.CtxLen = ctxLen

	req := sched.Request{
		Model:     sp.Model,
		Shape:     shape,
		Engine:    engine,
		GPUs:      sp.GPUsPerReplica,
		Labels:    sp.Labels,
		PortOwner: fmt.Sprintf("deployment:%s:%d", name, idx),
	}
	if c.Sched == nil {
		return Replica{}, "调度器未注入"
	}
	plan, rej := c.Sched.Schedule(req)
	if rej != nil {
		return Replica{}, rej.Reason
	}
	// 端点/探测主机：优先节点 Address（agent 上报的可达 IP），否则回退 Hostname
	// （主机名在多网卡/多 link-local 节点上不可靠：gpu01 主机名解析出数十个 fe80::，212 上则完全解析不到）
	host := plan.NodeID
	if c.Sched.Reg != nil {
		if nodes, err := c.Sched.Reg.List(nil); err == nil {
			for _, n := range nodes {
				if n.ID == plan.NodeID {
					switch {
					case n.Address != "":
						host = n.Address
					case n.Hostname != "":
						host = n.Hostname
					}
					break
				}
			}
		}
	}
	rs := ReplicaSpec{
		Deployment:     name,
		Index:          idx,
		ModelPath:      modelPath,
		Engine:         engine,
		Image:          sp.Image,
		Port:           plan.Port,
		GPUsPerReplica: sp.GPUsPerReplica,
		GPUIndexes:     plan.GPUIndexes,
		CtxLen:         ctxLen,
		GpuMemUtil:     sp.GpuMemUtil,
		ExtraArgs:      sp.ExtraArgs,
		NodeID:         plan.NodeID,
		NodeHost:       host,
	}
	handle, err := c.Launcher.Start(rs)
	if err != nil {
		// 拉起失败：释放端口，记录 failed（下轮退避重启，restarts 从 0 起）
		_ = c.Sched.ReleasePort(plan.NodeID, plan.Port)
		return Replica{
			Deployment: name, Index: idx, NodeID: plan.NodeID, GPUIndexes: plan.GPUIndexes,
			Port: plan.Port, Endpoint: fmt.Sprintf("http://%s:%d", host, plan.Port),
			Status: ReplicaFailed, Restarts: 0, LastError: err.Error(),
		}, ""
	}
	return Replica{
		Deployment: name, Index: idx, NodeID: plan.NodeID, GPUIndexes: plan.GPUIndexes,
		Port: plan.Port, Endpoint: fmt.Sprintf("http://%s:%d", host, plan.Port),
		Handle: handle, Status: ReplicaStarting,
	}, ""
}

// stopHandle 只停进程/容器（不动端口/行）。
func (c *Controller) stopHandle(r *Replica) {
	if c.Launcher != nil && r.Handle != "" {
		if err := c.Launcher.Stop(r.Handle); err != nil {
			c.logf("[deployment] 停止 %s 句柄 %s 失败: %v", r.Deployment, r.Handle, err)
		}
	}
}

// stopReplica 终止副本：记卡时（账本）+ 停句柄 + 释放端口 + 标记 terminated 写库。
func (c *Controller) stopReplica(r *Replica) {
	// 卡时账本：副本有开始时间才记（从未拉起的 pending/failed-未启动 不记）
	if r.StartedAt != "" && c.Store != nil {
		if err := c.Store.RecordReplicaUsage(*r, c.now()); err != nil {
			c.logf("[deployment] 卡时记录失败 %s#%d: %v", r.Deployment, r.Index, err)
		}
	}
	c.stopHandle(r)
	if c.Sched != nil && r.NodeID != "" && r.Port > 0 {
		_ = c.Sched.ReleasePort(r.NodeID, r.Port)
	}
	r.Status = ReplicaTerminated
	r.UpdatedAt = c.now().UTC().Format(time.RFC3339)
	if r.ID > 0 {
		_, _ = c.Store.UpsertReplica(*r)
	}
}

// syncRoute 同步网关路由（无 running 副本 → 删除路由）。
func (c *Controller) syncRoute(route string, targets []RouteTarget) {
	if c.SetRoute == nil {
		return
	}
	if err := c.SetRoute(route, targets); err != nil {
		c.logf("[deployment] 路由 %s 同步失败: %v", route, err)
	}
}

// Scale 调整部署期望副本数并立即收敛一次（控制台 /autoscale 与 autoscaler.Tick 的 ScaleFunc 共用）。
func (c *Controller) Scale(name string, replicas int) error {
	if replicas < 0 || replicas > 64 {
		return fmt.Errorf("replicas 须在 0-64（0=缩到 0）")
	}
	d, err := c.Store.Get(name)
	if err != nil {
		return err
	}
	d.Spec.Replicas = replicas
	if err := c.Store.SetSpec(d.Spec); err != nil {
		return err
	}
	return c.Reconcile()
}

// GPUHours 卡时统计（hours<=0 = 全部时间）：已结束副本账本 + 运行中副本实时折算。
func (c *Controller) GPUHours(hours int) ([]GPUHoursRow, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	var since time.Time
	if hours > 0 {
		since = now.Add(-time.Duration(hours) * time.Hour)
	}
	return c.Store.GPUHours(since, now)
}

// DeleteDeployment 删除部署：先停全部副本、释放端口、删路由，再删库。
func (c *Controller) DeleteDeployment(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, err := c.Store.Get(name)
	if err != nil {
		return err
	}
	for i := range d.Replicas {
		r := d.Replicas[i]
		if r.Status == ReplicaTerminated {
			continue
		}
		c.stopReplica(&r)
	}
	c.syncRoute(name, nil)
	_ = c.Store.DeleteAutoscale(name)
	return c.Store.Delete(name)
}

// RestartDeployment 重启全部副本（停旧实例 + 删行 → 下轮 Reconcile 重新拉起）。
func (c *Controller) RestartDeployment(name string) (*Deployment, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, err := c.Store.Get(name)
	if err != nil {
		return nil, err
	}
	for i := range d.Replicas {
		r := d.Replicas[i]
		if r.Status == ReplicaTerminated {
			continue
		}
		c.stopReplica(&r)
	}
	if err := c.Store.DeleteReplicasByDeployment(name); err != nil {
		return nil, err
	}
	c.syncRoute(name, nil)
	_ = c.Store.SetStatus(name, StatusPending, "手工重启：副本已清理，等待重新拉起")
	return c.Store.Get(name)
}

// elapsed 距 startedAt 的时长（解析失败按 0 处理）。
func elapsed(startedAt string, now time.Time) time.Duration {
	t := parseTS(startedAt)
	if t.IsZero() {
		return 0
	}
	return now.Sub(t)
}

func parseTS(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
