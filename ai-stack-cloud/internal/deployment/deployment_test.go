package deployment

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-stack-cloud/internal/modelctl"
	"ai-stack-cloud/internal/node"
	"ai-stack-cloud/internal/sched"
	"ai-stack-cloud/internal/store"
)

// fakeLauncher 可编程副本启动器。
type fakeLauncher struct {
	mu         sync.Mutex
	started    []ReplicaSpec
	stopped    []string
	failStart  int // 前 N 次 Start 失败
	startCalls int
}

func (f *fakeLauncher) Start(spec ReplicaSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	if f.startCalls <= f.failStart {
		return "", fmt.Errorf("模拟拉起失败 #%d", f.startCalls)
	}
	f.started = append(f.started, spec)
	return replicaContainerName(spec.Deployment, spec.Index), nil
}

func (f *fakeLauncher) Stop(handle string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, handle)
	return nil
}

func (f *fakeLauncher) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

// testEnv 测试环境：1 台 2 卡节点（每卡 24GB 空闲）+ 已就绪模型 + 可拨时钟。
type testEnv struct {
	ctrl   *Controller
	store  *Store
	launch *fakeLauncher
	reg    *node.Registry
	sched  *sched.Scheduler
	repo   *modelctl.Repo

	mu       sync.Mutex
	now      time.Time
	probe    map[string]bool // endpoint → 健康（缺省 true）
	routes   map[string][]RouteTarget
	routeLog []string
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "dep.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	reg := node.New(st.DB)
	// 2 卡 3090（每卡 24GB，空闲）
	if err := reg.Heartbeat(node.Node{ID: "n1", Hostname: "gpu01", Address: "172.25.1.52", Mode: "baremetal", GPUs: []node.GPU{
		{Index: 0, Model: "RTX 3090", VramMB: 24576, UsedMB: 0},
		{Index: 1, Model: "RTX 3090", VramMB: 24576, UsedMB: 0},
	}}); err != nil {
		t.Fatal(err)
	}
	repo := modelctl.NewRepo(st.DB, t.TempDir())
	repo.Fetcher = func(source, destDir string) (int64, string, error) { return 900, "sha-test", nil }
	if _, err := repo.Import(modelctl.Metadata{Name: "qwen", Version: "v1", Source: "file:///tmp/qwen", ParamsB: 0.5, Bits: 16, CtxLen: 4096, Engine: "vllm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.WaitReady("qwen", "v1", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	dst, err := NewStore(st.DB)
	if err != nil {
		t.Fatal(err)
	}
	env := &testEnv{
		store: dst, reg: reg, sched: sched.New(reg, st.DB), repo: repo,
		launch: &fakeLauncher{},
		now:    time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
		probe:  map[string]bool{},
		routes: map[string][]RouteTarget{},
	}
	env.ctrl = &Controller{
		Store: dst, Sched: env.sched, Repo: repo, Launcher: env.launch,
		Prober: func(endpoint string) bool {
			env.mu.Lock()
			defer env.mu.Unlock()
			v, ok := env.probe[endpoint]
			return !ok || v
		},
		SetRoute: func(route string, targets []RouteTarget) error {
			env.mu.Lock()
			defer env.mu.Unlock()
			if len(targets) == 0 {
				delete(env.routes, route)
				env.routeLog = append(env.routeLog, route+":0")
				return nil
			}
			cp := make([]RouteTarget, len(targets))
			copy(cp, targets)
			env.routes[route] = cp
			env.routeLog = append(env.routeLog, fmt.Sprintf("%s:%d", route, len(targets)))
			return nil
		},
		NowFn:        func() time.Time { env.mu.Lock(); defer env.mu.Unlock(); return env.now },
		Backoff:      time.Second,
		Logf:         t.Logf,
		StartTimeout: 30 * time.Second,
	}
	return env
}

func (e *testEnv) advance(d time.Duration) {
	e.mu.Lock()
	e.now = e.now.Add(d)
	e.mu.Unlock()
}

func (e *testEnv) setProbe(endpoint string, ok bool) {
	e.mu.Lock()
	e.probe[endpoint] = ok
	e.mu.Unlock()
}

func (e *testEnv) route(route string) []RouteTarget {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.routes[route]
}

func mustCreate(t *testing.T, s *Store, sp Spec) *Deployment {
	t.Helper()
	d, err := s.Create(sp)
	if err != nil {
		t.Fatalf("创建部署失败: %v", err)
	}
	return d
}

// 校验 + 默认值 + 重名拒绝。
func TestCreateValidation(t *testing.T) {
	env := newEnv(t)
	if _, err := env.store.Create(Spec{Name: "", Model: "qwen", Version: "v1", Replicas: 1}); err == nil {
		t.Error("空 name 应拒绝")
	}
	if _, err := env.store.Create(Spec{Name: "Bad Name", Model: "qwen", Version: "v1", Replicas: 1}); err == nil {
		t.Error("非法 name 应拒绝")
	}
	if _, err := env.store.Create(Spec{Name: "ok", Model: "", Version: "v1", Replicas: 1}); err == nil {
		t.Error("空 model 应拒绝")
	}
	if _, err := env.store.Create(Spec{Name: "ok", Model: "qwen", Version: "v1", Replicas: -1}); err == nil {
		t.Error("负 replicas 应拒绝")
	}
	d, err := env.store.Create(Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1})
	if err != nil {
		t.Fatal(err)
	}
	if d.Spec.GPUsPerReplica != 1 || d.Spec.MaxRestarts != 3 || d.Spec.Engine != "vllm" {
		t.Errorf("默认值不对: %+v", d.Spec)
	}
	if _, err := env.store.Create(Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1}); err == nil {
		t.Error("重名应拒绝")
	}
}

// 部署 → deploying → running；副本参数与路由 targets 正确。
func TestReconcileDeployToRunning(t *testing.T) {
	env := newEnv(t)
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 2})
	// 第一轮：调度 + 拉起（status=starting）
	if err := env.ctrl.Reconcile(); err != nil {
		t.Fatal(err)
	}
	d, _ := env.store.Get("qwen-prod")
	if d.Status != StatusDeploying {
		t.Fatalf("第一轮后应 deploying，得到 %s（%s）", d.Status, d.Message)
	}
	if len(d.Replicas) != 2 {
		t.Fatalf("应有 2 个副本，得到 %d", len(d.Replicas))
	}
	for _, r := range d.Replicas {
		if r.Status != ReplicaStarting {
			t.Errorf("副本 #%d 应 starting，得到 %s", r.Index, r.Status)
		}
		if r.NodeID != "n1" || !strings.HasPrefix(r.Endpoint, "http://172.25.1.52:") {
			t.Errorf("副本 #%d 节点/端点不对: %s %s", r.Index, r.NodeID, r.Endpoint)
		}
	}
	// 第二套：探活通过 → running，路由同步 2 targets
	if err := env.ctrl.Reconcile(); err != nil {
		t.Fatal(err)
	}
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusRunning || d.Ready != 2 || d.Desired != 2 {
		t.Fatalf("应 running 2/2，得到 %s ready=%d desired=%d", d.Status, d.Ready, d.Desired)
	}
	rt := env.route("qwen-prod")
	if len(rt) != 2 {
		t.Fatalf("路由应有 2 个 target，得到 %d", len(rt))
	}
	for _, tg := range rt {
		if tg.Model != "qwen-prod" || tg.Weight != 100 || !strings.HasPrefix(tg.URL, "http://172.25.1.52:") {
			t.Errorf("target 不对: %+v", tg)
		}
	}
	// launcher 收到的参数：模型池路径 / 引擎 / 卡号 / 端口
	env.launch.mu.Lock()
	defer env.launch.mu.Unlock()
	if len(env.launch.started) != 2 {
		t.Fatalf("应拉起 2 次，得到 %d", len(env.launch.started))
	}
	for i, sp := range env.launch.started {
		if sp.Engine != "vllm" || sp.ModelPath == "" || !strings.HasSuffix(sp.ModelPath, filepath.Join("qwen", "v1")) {
			t.Errorf("拉起参数 #%d 不对: %+v", i, sp)
		}
		if sp.CtxLen != 4096 || sp.Port <= 0 || sp.NodeHost != "172.25.1.52" || sp.NodeID != "n1" {
			t.Errorf("拉起参数 #%d 不对: %+v", i, sp)
		}
	}
}

// 缩容：2 → 1 终止多余副本、路由收敛；1 → 0 全部清理 + 路由删除 + stopped。
func TestScaleDownAndZero(t *testing.T) {
	env := newEnv(t)
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 2})
	_ = env.ctrl.Reconcile()
	_ = env.ctrl.Reconcile()
	d, _ := env.store.Get("qwen-prod")
	if d.Status != StatusRunning {
		t.Fatalf("应 running，得到 %s", d.Status)
	}
	// 缩到 1
	d.Spec.Replicas = 1
	if err := env.store.SetSpec(d.Spec); err != nil {
		t.Fatal(err)
	}
	_ = env.ctrl.Reconcile()
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusRunning || d.Ready != 1 || len(d.Replicas) != 1 {
		t.Fatalf("缩容后应 running 1/1，得到 %s ready=%d replicas=%d", d.Status, d.Ready, len(d.Replicas))
	}
	if got := env.route("qwen-prod"); len(got) != 1 {
		t.Fatalf("路由应剩 1 个 target，得到 %d", len(got))
	}
	if len(env.launch.stopped) != 1 {
		t.Errorf("应停止 1 个旧句柄，得到 %v", env.launch.stopped)
	}
	// 缩到 0
	d.Spec.Replicas = 0
	_ = env.store.SetSpec(d.Spec)
	_ = env.ctrl.Reconcile()
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusStopped || len(d.Replicas) != 0 {
		t.Fatalf("缩 0 后应 stopped 且无副本，得到 %s replicas=%d", d.Status, len(d.Replicas))
	}
	if got := env.route("qwen-prod"); len(got) != 0 {
		t.Errorf("缩 0 后路由应删除，得到 %v", got)
	}
	// 端口已全部释放
	var n int
	_ = env.store.DB.QueryRow(`SELECT COUNT(*) FROM port_alloc WHERE owner LIKE 'deployment:qwen-prod:%'`).Scan(&n)
	if n != 0 {
		t.Errorf("缩 0 后端口应全部释放，剩 %d", n)
	}
}

// 失败重启：首次拉起失败 → failed；退避到期后重试成功 → running（restarts=1）。
func TestFailedReplicaRestartBackoff(t *testing.T) {
	env := newEnv(t)
	env.launch.failStart = 1
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1, MaxRestarts: 3})
	_ = env.ctrl.Reconcile() // Start 失败 → replica failed
	d, _ := env.store.Get("qwen-prod")
	if d.Status != StatusFailed {
		t.Fatalf("拉起失败后应 failed，得到 %s（%s）", d.Status, d.Message)
	}
	if len(d.Replicas) != 1 || d.Replicas[0].Status != ReplicaFailed || !strings.Contains(d.Replicas[0].LastError, "模拟拉起失败") {
		t.Fatalf("副本应 failed 且带错误: %+v", d.Replicas)
	}
	// 退避未到期（< 1s）：不重试
	env.advance(500 * time.Millisecond)
	_ = env.ctrl.Reconcile()
	if env.launch.startCount() != 0 {
		t.Errorf("退避未到期不应重启，started=%d", env.launch.startCount())
	}
	// 退避到期：重试成功 → starting（restarts=1）
	env.advance(time.Second)
	_ = env.ctrl.Reconcile()
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusDeploying || len(d.Replicas) != 1 || d.Replicas[0].Restarts != 1 || d.Replicas[0].Status != ReplicaStarting {
		t.Fatalf("重启后应 starting restarts=1，得到 %s %+v", d.Status, d.Replicas)
	}
	// 探活通过 → running
	_ = env.ctrl.Reconcile()
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusRunning || d.Ready != 1 {
		t.Fatalf("重启后应 running，得到 %s", d.Status)
	}
	// 重启不得泄漏端口：port_alloc 应只剩 1 条（当前副本端口）
	var nalloc int
	_ = env.store.DB.QueryRow(`SELECT COUNT(*) FROM port_alloc WHERE owner LIKE 'deployment:qwen-prod:%'`).Scan(&nalloc)
	if nalloc != 1 {
		t.Errorf("重启后端口分配应只剩 1 条，得到 %d（旧端口未释放）", nalloc)
	}
	if d.Replicas[0].Port != 0 {
		var row int
		_ = env.store.DB.QueryRow(`SELECT COUNT(*) FROM port_alloc WHERE port=?`, d.Replicas[0].Port).Scan(&row)
		if row != 1 {
			t.Errorf("当前副本端口 %d 应已分配", d.Replicas[0].Port)
		}
	}
}

// 超过 MaxRestarts：不再重试，部署终态 failed。
func TestMaxRestartsExhausted(t *testing.T) {
	env := newEnv(t)
	env.launch.failStart = 1000 // 一直失败
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1, MaxRestarts: 2})
	_ = env.ctrl.Reconcile() // 初始失败
	for i := 0; i < 6; i++ {
		env.advance(2 * time.Second)
		_ = env.ctrl.Reconcile()
	}
	d, _ := env.store.Get("qwen-prod")
	if d.Status != StatusFailed {
		t.Fatalf("应 failed，得到 %s", d.Status)
	}
	if d.Replicas[0].Restarts != 2 {
		t.Errorf("restarts 应封顶 2，得到 %d", d.Replicas[0].Restarts)
	}
	if env.launch.startCalls != 3 { // 初始 1 + 重启 2
		t.Errorf("Start 总调用应 3 次（1+MaxRestarts），得到 %d", env.launch.startCalls)
	}
}

// 探活失败：running → failed，部署 degraded（部分可用），路由只剩健康副本。
func TestProbeFailureDegrades(t *testing.T) {
	env := newEnv(t)
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 2})
	_ = env.ctrl.Reconcile()
	_ = env.ctrl.Reconcile()
	d, _ := env.store.Get("qwen-prod")
	if d.Status != StatusRunning {
		t.Fatalf("应 running，得到 %s", d.Status)
	}
	bad := d.Replicas[0].Endpoint
	env.setProbe(bad, false)
	_ = env.ctrl.Reconcile()
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusDegraded {
		t.Fatalf("一个副本探活失败应 degraded，得到 %s", d.Status)
	}
	if got := env.route("qwen-prod"); len(got) != 1 || got[0].URL == bad {
		t.Fatalf("路由应只剩健康副本，得到 %+v", got)
	}
	// 恢复：退避到期后重启 → running
	env.setProbe(bad, true)
	env.advance(2 * time.Second)
	_ = env.ctrl.Reconcile() // 重启（starting）
	_ = env.ctrl.Reconcile() // 探活通过 → running
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusRunning || d.Ready != 2 {
		t.Fatalf("恢复后应 running 2/2，得到 %s ready=%d（%s）", d.Status, d.Ready, d.Message)
	}
}

// 模型未就绪 / 资源不足：部署 pending 并带明确原因。
func TestPendingWhenModelNotReadyOrNoCapacity(t *testing.T) {
	env := newEnv(t)
	// 不存在的模型
	mustCreate(t, env.store, Spec{Name: "bad-model", Model: "nope", Version: "v1", Replicas: 1})
	_ = env.ctrl.Reconcile()
	d, _ := env.store.Get("bad-model")
	if d.Status != StatusPending || !strings.Contains(d.Message, "不存在") {
		t.Errorf("模型不存在应 pending 带原因，得到 %s: %s", d.Status, d.Message)
	}
	// 资源不足：一次要 4 卡但节点只有 2 卡
	mustCreate(t, env.store, Spec{Name: "too-big", Model: "qwen", Version: "v1", Replicas: 1, GPUsPerReplica: 4})
	_ = env.ctrl.Reconcile()
	d, _ = env.store.Get("too-big")
	if d.Status != StatusPending || !strings.Contains(d.Message, "显存不足") && !strings.Contains(d.Message, "达标") {
		t.Errorf("资源不足应 pending 带调度原因，得到 %s: %s", d.Status, d.Message)
	}
}

// 删除部署：停副本 + 删路由 + 删库。
func TestDeleteDeployment(t *testing.T) {
	env := newEnv(t)
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1})
	_ = env.ctrl.Reconcile()
	_ = env.ctrl.Reconcile()
	if err := env.ctrl.DeleteDeployment("qwen-prod"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Get("qwen-prod"); err == nil {
		t.Error("删除后应查不到")
	}
	if got := env.route("qwen-prod"); len(got) != 0 {
		t.Errorf("删除后路由应清空，得到 %v", got)
	}
	if len(env.launch.stopped) == 0 {
		t.Error("应停止副本句柄")
	}
	var n int
	_ = env.store.DB.QueryRow(`SELECT COUNT(*) FROM port_alloc WHERE owner LIKE 'deployment:qwen-prod:%'`).Scan(&n)
	if n != 0 {
		t.Errorf("删除后端口应释放，剩 %d", n)
	}
}

// 重启：停旧副本、删行 → 下轮重新拉起。
func TestRestartDeployment(t *testing.T) {
	env := newEnv(t)
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1})
	_ = env.ctrl.Reconcile()
	_ = env.ctrl.Reconcile()
	before := env.launch.startCount()
	if _, err := env.ctrl.RestartDeployment("qwen-prod"); err != nil {
		t.Fatal(err)
	}
	_ = env.ctrl.Reconcile()
	if env.launch.startCount() != before+1 {
		t.Errorf("重启应重新拉起一次，started=%d before=%d", env.launch.startCount(), before)
	}
}

// DockerReplicaLauncher：docker run 命令形态 + 各引擎 serve 参数。
func TestDockerServeArgs(t *testing.T) {
	v := serveArgs(ReplicaSpec{Deployment: "qwen-prod", Engine: "vllm", ModelPath: "/pool/qwen/v1", GPUsPerReplica: 2, CtxLen: 8192, GpuMemUtil: 0.85, ExtraArgs: []string{"--enforce-eager"}})
	joined := strings.Join(v, " ")
	for _, want := range []string{"--model /pool/qwen/v1", "--served-model-name qwen-prod", "--tensor-parallel-size 2", "--max-model-len 8192", "--gpu-memory-utilization 0.85", "--enforce-eager"} {
		if !strings.Contains(joined, want) {
			t.Errorf("vllm 参数缺 %q: %s", want, joined)
		}
	}
	l := serveArgs(ReplicaSpec{Deployment: "g", Engine: "llamacpp", ModelPath: "/pool/gguf/q4.gguf", CtxLen: 4096})
	if strings.Join(l, " ") != "-m /pool/gguf/q4.gguf --host 0.0.0.0 --port 8000 -c 4096 -ngl 99" {
		t.Errorf("llamacpp 参数不对: %v", l)
	}
	s := strings.Join(serveArgs(ReplicaSpec{Deployment: "s", Engine: "sglang", ModelPath: "/p", GPUsPerReplica: 2, CtxLen: 4096}), " ")
	if !strings.Contains(s, "sglang.launch_server") || !strings.Contains(s, "--tp 2") {
		t.Errorf("sglang 参数不对: %s", s)
	}

	var gotCmd string
	launch := &DockerReplicaLauncher{Runner: runnerFunc(func(host, cmd string) (string, error) {
		gotCmd = host + "|" + cmd
		return "container-id", nil
	}), OTELEndpoint: "http://pime:8090/api/v1/engine/otlp"}
	h, err := launch.Start(ReplicaSpec{Deployment: "qwen-prod", Index: 1, Engine: "vllm", Image: "vllm/vllm-openai:v0.18.0",
		ModelPath: "/pool/qwen/v1", Port: 40123, GPUsPerReplica: 1, GPUIndexes: []int{1}, CtxLen: 4096, NodeHost: "gpu01"})
	if err != nil {
		t.Fatal(err)
	}
	if h != "pime-dep-qwen-prod-1" {
		t.Errorf("句柄应为容器名，得到 %s", h)
	}
	for _, want := range []string{"gpu01|docker run -d --name pime-dep-qwen-prod-1", `--gpus '"device=1"'`, "-p 40123:8000", "-v '/pool/qwen/v1:/pool/qwen/v1:ro'", "vllm/vllm-openai:v0.18.0", "OTEL_EXPORTER_OTLP_ENDPOINT", "'--served-model-name' 'qwen-prod'"} {
		if !strings.Contains(gotCmd, want) {
			t.Errorf("docker 命令缺 %q:\n%s", want, gotCmd)
		}
	}
}

type runnerFunc func(host, cmd string) (string, error)

func (f runnerFunc) Run(host, cmd string) (string, error) { return f(host, cmd) }

// K8sReplicaLauncher：manifest 形态 + kubectl 调用。
func TestK8sManifestAndStart(t *testing.T) {
	var cmds []string
	launch := &K8sReplicaLauncher{Runner: runnerFunc(func(host, cmd string) (string, error) {
		cmds = append(cmds, cmd)
		return "pod/pime-dep-qwen-prod-0 created", nil
	}), Namespace: "pime"}
	h, err := launch.Start(ReplicaSpec{Deployment: "qwen-prod", Index: 0, Engine: "vllm",
		Image: "docker.io/local-pime/vllm-openai:v0.18.0", ModelPath: "/data/pime/models/qwen2.5-0.5b-instruct/hf-v1",
		Port: 40123, GPUsPerReplica: 1, GPUIndexes: []int{0}, CtxLen: 4096, NodeID: "gpu01", NodeHost: "172.25.1.52"})
	if err != nil {
		t.Fatal(err)
	}
	if h != "pime-dep-qwen-prod-0" {
		t.Errorf("句柄应为 Pod 名，得到 %s", h)
	}
	var apply string
	for _, c := range cmds {
		if strings.Contains(c, "kubectl -n pime apply") {
			apply = c
		}
	}
	if apply == "" {
		t.Fatalf("应调用 kubectl apply，cmds=%v", cmds)
	}
	for _, want := range []string{
		"kind: Pod", "name: pime-dep-qwen-prod-0", "namespace: pime",
		"restartPolicy: Never", "kubernetes.io/hostname: gpu01",
		"nvidia.com/gpu: \"1\"", "hostPort: 40123", "containerPort: 8000",
		"mountPath: /data/pime/models/qwen2.5-0.5b-instruct/hf-v1",
		"path: /data/pime/models/qwen2.5-0.5b-instruct/hf-v1",
		"docker.io/local-pime/vllm-openai:v0.18.0",
		`["python3","-m","vllm.entrypoints.openai.api_server"]`,
		`"--served-model-name","qwen-prod"`, `"--max-model-len","4096"`, `"--tensor-parallel-size","1"`,
	} {
		if !strings.Contains(apply, want) {
			t.Errorf("manifest 缺 %q:\n%s", want, apply)
		}
	}
	// Stop → kubectl delete
	_ = launch.Stop(h)
	foundDel := false
	for _, c := range cmds {
		if strings.Contains(c, "kubectl -n pime delete pod pime-dep-qwen-prod-0") {
			foundDel = true
		}
	}
	if !foundDel {
		t.Errorf("Stop 应调 kubectl delete，cmds=%v", cmds)
	}
}

// 卡时账本：运行中实时折算 → 缩 0 入账 → 时间窗过滤。
func TestGPUHoursLedger(t *testing.T) {
	env := newEnv(t)
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 2})
	_ = env.ctrl.Reconcile()
	_ = env.ctrl.Reconcile() // 2 副本 running
	env.advance(time.Hour)
	rows, err := env.ctrl.GPUHours(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Deployment != "qwen-prod" {
		t.Fatalf("应有 1 行 qwen-prod，得到 %+v", rows)
	}
	if rows[0].LiveHours < 1.99 || rows[0].LiveHours > 2.01 {
		t.Errorf("运行中 1h × 2 副本 × 1 卡 应 ≈2.0 GPU·h，得到 %.3f", rows[0].LiveHours)
	}
	if rows[0].ClosedHours != 0 {
		t.Errorf("未终止时账本应为 0，得到 %.3f", rows[0].ClosedHours)
	}
	// 缩到 0 → 两副本入账（closed=2.0，live=0）
	d, _ := env.store.Get("qwen-prod")
	d.Spec.Replicas = 0
	_ = env.store.SetSpec(d.Spec)
	_ = env.ctrl.Reconcile()
	rows, _ = env.ctrl.GPUHours(0)
	if len(rows) != 1 || rows[0].ClosedHours < 1.99 || rows[0].LiveHours != 0 {
		t.Fatalf("缩 0 后应 closed≈2.0 live=0，得到 %+v", rows)
	}
	// 再等 2h：最近 1h 窗口应无卡时（已结束的账本在窗口外）
	env.advance(2 * time.Hour)
	rows, _ = env.ctrl.GPUHours(1)
	if len(rows) != 0 {
		t.Errorf("窗口内无卡时应为空，得到 %+v", rows)
	}
	rows, _ = env.ctrl.GPUHours(0)
	if len(rows) != 1 || rows[0].TotalHours < 1.99 {
		t.Errorf("全量窗口应仍有 2.0 GPU·h，得到 %+v", rows)
	}
}

// 自动扩缩策略存储（规范化 + CRUD）+ Controller.Scale。
func TestAutoscalePolicyStoreAndScale(t *testing.T) {
	env := newEnv(t)
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1})
	// 规范化：冷却 <600 强制 600；max<min 修正为 min；默认 scale_down_after 600
	if err := env.store.SetAutoscale(AutoscalePolicy{Deployment: "qwen-prod", Enabled: true, MinReplicas: 3, MaxReplicas: 1, P99Ms: 800, CooldownS: 60}); err != nil {
		t.Fatal(err)
	}
	p, err := env.store.GetAutoscale("qwen-prod")
	if err != nil || p == nil {
		t.Fatalf("应能取到策略: %v %v", err, p)
	}
	if p.CooldownS != 600 || p.MaxReplicas != 3 || p.MinReplicas != 3 || p.ScaleDownAfterS != 600 || !p.Enabled || p.P99Ms != 800 {
		t.Errorf("规范化不对: %+v", p)
	}
	if all, _ := env.store.ListAutoscale(); len(all) != 1 {
		t.Errorf("ListAutoscale 应 1 条，得到 %d", len(all))
	}
	if p2, _ := env.store.GetAutoscale("nope"); p2 != nil {
		t.Error("不存在应返回 nil")
	}
	// Controller.Scale：改期望副本 + 收敛
	if err := env.ctrl.Scale("qwen-prod", 2); err != nil {
		t.Fatal(err)
	}
	d, _ := env.store.Get("qwen-prod")
	if d.Spec.Replicas != 2 || len(d.Replicas) != 2 {
		t.Fatalf("Scale 到 2 后应有 2 副本: spec=%d replicas=%d", d.Spec.Replicas, len(d.Replicas))
	}
	if err := env.ctrl.Scale("qwen-prod", 0); err != nil {
		t.Fatal(err)
	}
	d, _ = env.store.Get("qwen-prod")
	if d.Status != StatusStopped || d.Spec.Replicas != 0 {
		t.Fatalf("Scale 到 0 应 stopped: %s spec=%d", d.Status, d.Spec.Replicas)
	}
	if err := env.ctrl.Scale("qwen-prod", -1); err == nil {
		t.Error("负副本应拒绝")
	}
	// 删除部署连带删策略
	if err := env.ctrl.DeleteDeployment("qwen-prod"); err != nil {
		t.Fatal(err)
	}
	if p, _ := env.store.GetAutoscale("qwen-prod"); p != nil {
		t.Errorf("删除部署应连带删策略: %+v", p)
	}
}
