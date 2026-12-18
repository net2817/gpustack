package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeRunner 可编程的容器行为：记录调用，模拟退出与健康。
type fakeRunner struct {
	mu sync.Mutex

	// running: 容器名 → 是否运行
	running map[string]bool
	// runErr: 下一次 Run 返回的错误
	runErr map[string]error
	// started 计数（按容器名）
	runs map[string]int

	startedCh chan string // 每次 Run 发出容器名（缓冲）
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		running:   map[string]bool{},
		runErr:    map[string]error{},
		runs:      map[string]int{},
		startedCh: make(chan string, 64),
	}
}

func (f *fakeRunner) Run(ctx context.Context, spec Spec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.runErr[spec.Name]; ok && err != nil {
		return "", err
	}
	f.runs[spec.Name]++
	f.running[spec.Name] = true
	select {
	case f.startedCh <- spec.Name:
	default:
	}
	return fmt.Sprintf("id-%s-%d", spec.Name, f.runs[spec.Name]), nil
}

func (f *fakeRunner) Stop(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.running, name)
	return nil
}

func (f *fakeRunner) IsRunning(ctx context.Context, name string) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.running[name]
	if !ok {
		return false, false, errors.New("no such container")
	}
	return r, !r, nil
}

// kill 模拟引擎进程被杀。
func (f *fakeRunner) kill(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[name] = false
}

// waitFor 轮询等待条件成立（带超时）。
func waitFor(t *testing.T, s *Supervisor, cond func(Status) bool, desc string, timeout time.Duration) Status {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := s.Status()
		if cond(st) {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待 %s 超时，当前: %+v", desc, s.Status())
	return Status{}
}

// waitState 轮询等待状态机到达目标状态。
func waitState(t *testing.T, s *Supervisor, target State, timeout time.Duration) Status {
	t.Helper()
	return waitFor(t, s, func(st Status) bool { return st.State == target }, string(target), timeout)
}

// healthyServer 健康端点：可控的响应开关。
type healthyServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	healthy bool
}

func newHealthyServer() *healthyServer {
	h := &healthyServer{healthy: true}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.healthy {
			w.WriteHeader(200)
		} else {
			w.WriteHeader(503)
		}
	}))
	return h
}

// 用测试服务器替换健康探测与硬件查询。badPorts 上的端口一律返回 503。
func stubEnv(t *testing.T, h *healthyServer, freeVram uint64, badPorts ...string) {
	t.Helper()
	origProbe, origVram, origArch := healthProbe, freeVramFn, archFn
	probe := func(url string, timeout time.Duration) (int, error) {
		for _, p := range badPorts {
			if contains(url, ":"+p) {
				return 503, nil
			}
		}
		if h == nil {
			return 0, errors.New("connection refused")
		}
		resp, err := http.Get(h.srv.URL)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}
	healthProbe = probe
	freeVramFn = func(ctx context.Context) (uint64, error) { return freeVram, nil }
	archFn = func() string { return "amd64" }
	t.Cleanup(func() { healthProbe, freeVramFn, archFn = origProbe, origVram, origArch })
}

func fastSup(f *fakeRunner) *Supervisor {
	s := NewSupervisor(f)
	s.HealthTimeout = 300 * time.Millisecond
	s.PollInterval = 20 * time.Millisecond
	return s
}

func testSpec(name string) Spec {
	return Spec{Name: name, Image: "vllm:latest", Arch: "amd64", Port: 40000,
		VramRequiredMB: 8000, HealthPath: "/health", Version: "v1"}
}

// ---------- 预检 ----------

func TestPrecheckArchMismatch(t *testing.T) {
	archFn = func() string { return "arm64" }
	s := NewSupervisor(newFakeRunner())
	err := s.Precheck(context.Background(), testSpec("m"))
	if err == nil || !contains(err.Error(), "架构不匹配") {
		t.Errorf("应拒绝架构不匹配: %v", err)
	}
}

func TestPrecheckVramInsufficient(t *testing.T) {
	stubEnv(t, nil, 4096) // 只有 4GiB
	s := NewSupervisor(newFakeRunner())
	err := s.Precheck(context.Background(), testSpec("m"))
	if err == nil || !contains(err.Error(), "显存不足") {
		t.Errorf("应拒绝显存不足: %v", err)
	}
	if !contains(err.Error(), "4096") || !contains(err.Error(), "8000") {
		t.Errorf("拒绝原因应含具体数字: %v", err)
	}
}

func TestPrecheckPass(t *testing.T) {
	stubEnv(t, nil, 24576)
	s := NewSupervisor(newFakeRunner())
	if err := s.Precheck(context.Background(), testSpec("m")); err != nil {
		t.Errorf("显存充足应通过: %v", err)
	}
}

// ---------- 启动与健康 ----------

func TestStartHealthy(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	stubEnv(t, h, 24576)
	f := newFakeRunner()
	s := fastSup(f)
	if err := s.Start(context.Background(), testSpec("eng")); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if st := s.Status(); st.State != StateHealthy {
		t.Errorf("期望 healthy，得到 %s", st.State)
	}
}

func TestStartHealthTimeout(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	h.mu.Lock()
	h.healthy = false // 永远 503
	h.mu.Unlock()
	stubEnv(t, h, 24576)
	f := newFakeRunner()
	s := fastSup(f)
	// 健康检查超时（300ms 内不就绪）→ Failed；注意容器一直 running，
	// 所以走超时路径而不是重启路径
	err := s.Start(context.Background(), testSpec("eng"))
	if err == nil || !contains(err.Error(), "健康检查超时") {
		t.Fatalf("期望超时报错: %v", err)
	}
	if st := s.Status(); st.State != StateFailed {
		t.Errorf("超时应置 Failed，得到 %s", st.State)
	}
}

// ---------- 异常退出与自动重启 ----------

// 杀掉引擎进程后 30s 内自动恢复（PRD 验收；这里用短周期等价验证，
// 真机 30s 时限在 80 机集成测试复测）。
func TestKillAutoRestartRecovers(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	stubEnv(t, h, 24576)
	f := newFakeRunner()
	s := fastSup(f)
	if err := s.Start(context.Background(), testSpec("eng")); err != nil {
		t.Fatal(err)
	}
	// 模拟杀进程
	f.kill("eng")
	go s.Watch(context.Background())

	// 恢复循环应拉起新容器并转 Healthy（远小于 30s）；等待重启计数递增，
	// 避免 Start 阶段的旧 Healthy 状态造成误判
	st := waitFor(t, s, func(st Status) bool {
		return st.State == StateHealthy && st.Restarts >= 1
	}, "重启后恢复", 10*time.Second)
	if st.Restarts != 1 {
		t.Errorf("应有 1 次重启记录，得到 %d", st.Restarts)
	}
	if !contains(st.Message, "恢复") {
		t.Errorf("消息应说明已恢复: %s", st.Message)
	}
}

// 连续 3 次重启失败 → 标红告警（Failed）。
func TestRestartExhaustedMarksFailed(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	stubEnv(t, h, 24576)
	f := newFakeRunner()
	// 新容器一律不可达健康端点（健康探测看的是固定端口，引擎死了就是 refused）
	s := fastSup(f)
	if err := s.Start(context.Background(), testSpec("eng")); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.healthy = false // 杀掉后健康端点 503 → 每次重启都失败
	h.mu.Unlock()
	f.kill("eng")
	go s.Watch(context.Background())

	st := waitState(t, s, StateFailed, 10*time.Second)
	if st.Restarts != 3 {
		t.Errorf("应恰好重启 3 次，得到 %d", st.Restarts)
	}
	if !contains(st.Message, "标红") {
		t.Errorf("失败消息应含标红告警语义: %s", st.Message)
	}
}

// Run 全部失败也计满 3 次。
func TestRestartRunErrExhausted(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	stubEnv(t, h, 24576)
	f := newFakeRunner()
	s := fastSup(f)
	if err := s.Start(context.Background(), testSpec("eng")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.runErr["eng"] = errors.New("docker daemon 宕机")
	f.mu.Unlock()
	f.kill("eng")
	go s.Watch(context.Background())
	st := waitState(t, s, StateFailed, 10*time.Second)
	if st.Restarts != 3 {
		t.Errorf("应计满 3 次，得到 %d", st.Restarts)
	}
}

// ---------- 升级与回滚 ----------

func TestUpgradeSuccess(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	stubEnv(t, h, 24576)
	f := newFakeRunner()
	s := fastSup(f)
	if err := s.Start(context.Background(), testSpec("eng")); err != nil {
		t.Fatal(err)
	}
	// 升级到 v2：新容器名 eng-new 也指向健康端点（同一测试服务器）
	next := testSpec("eng")
	next.Version = "v2"
	if err := s.Upgrade(context.Background(), next); err != nil {
		t.Fatalf("升级应成功: %v", err)
	}
	if st := s.Status(); st.State != StateHealthy || st.Version != "v2" {
		t.Errorf("升级后应 healthy/v2，得到 %+v", st)
	}
	// 旧容器应被停掉
	if _, ok := f.running["eng"]; ok {
		t.Error("旧容器应已停止")
	}
}

func TestUpgradeRollbackKeepsService(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	stubEnv(t, h, 24576)
	f := newFakeRunner()
	s := fastSup(f)
	if err := s.Start(context.Background(), testSpec("eng")); err != nil {
		t.Fatal(err)
	}
	// 新版本启动失败（docker 报错）
	f.mu.Lock()
	f.runErr["eng-new"] = errors.New("image not found")
	f.mu.Unlock()

	next := testSpec("eng")
	next.Version = "v2"
	err := s.Upgrade(context.Background(), next)
	if err == nil || !contains(err.Error(), "回滚") {
		t.Fatalf("升级失败应报回滚: %v", err)
	}
	st := s.Status()
	// 旧服务不受影响：状态仍是 healthy，旧容器仍在运行
	if st.State != StateHealthy {
		t.Errorf("回滚后旧服务应继续 healthy，得到 %s (%s)", st.State, st.Message)
	}
	if st.Version != "v1" {
		t.Errorf("版本应回退到 v1，得到 %s", st.Version)
	}
	if !f.running["eng"] {
		t.Error("旧容器应仍在运行")
	}
}

// 升级健康检查失败 → 回滚，旧容器继续服务。
func TestUpgradeHealthFailRollback(t *testing.T) {
	h := newHealthyServer()
	defer h.srv.Close()
	// 新容器用 40001 端口，探测一律 503 → 新版本永远不健康
	stubEnv(t, h, 24576, "40001")
	f := newFakeRunner()
	s := fastSup(f)
	if err := s.Start(context.Background(), testSpec("eng")); err != nil {
		t.Fatal(err)
	}
	next := testSpec("eng-new")
	next.Version = "v2"
	next.Port = 40001
	err := s.Upgrade(context.Background(), next)
	if err == nil || !contains(err.Error(), "回滚") {
		t.Fatalf("应报回滚: %v", err)
	}
	st := s.Status()
	if st.State != StateHealthy || !f.running["eng"] {
		t.Errorf("旧服务应不受影响: %+v running=%v", st, f.running["eng"])
	}
	if contains(st.Message, "已升级") {
		t.Errorf("不应显示升级成功: %s", st.Message)
	}
}

// 非 healthy 状态禁止升级。
func TestUpgradeRequiresHealthy(t *testing.T) {
	s := NewSupervisor(newFakeRunner())
	err := s.Upgrade(context.Background(), testSpec("x"))
	if err == nil || !contains(err.Error(), "不允许升级") {
		t.Errorf("非 healthy 应拒绝升级: %v", err)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 ||
		(func() bool {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
			return false
		})())
}
