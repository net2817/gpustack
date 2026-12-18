package jobs

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-stack-cloud/internal/queue"
	"ai-stack-cloud/internal/store"
)

// fakeLauncher 桩。
type fakeLauncher struct {
	mu      sync.Mutex
	started map[string][]string
	stopped map[string]int
	logs    map[string]string
	failN   map[string]int // jobID 前 N 次 Start 失败（重试测试）
	calls   map[string]int
}

func newFake() *fakeLauncher {
	return &fakeLauncher{
		started: map[string][]string{}, stopped: map[string]int{},
		logs: map[string]string{}, failN: map[string]int{}, calls: map[string]int{},
	}
}

func (f *fakeLauncher) EnvFor(jobID string, spec *Spec, nodes []string, rank int) map[string]string {
	return TrainEnv(spec, nodes, rank)
}

func (f *fakeLauncher) Start(jobID string, spec *Spec, nodes []string) ([]string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[jobID]++
	if f.failN[jobID] >= f.calls[jobID] {
		return nil, "", fmt.Errorf("模拟拉起失败 #%d", f.calls[jobID])
	}
	var handles []string
	for _, n := range nodes {
		handles = append(handles, jobID+"@"+n)
	}
	f.started[jobID] = handles
	addr := ""
	if spec.SSH {
		addr = "ssh://dev@10.0.0.1:2200"
	}
	return handles, addr, nil
}

func (f *fakeLauncher) Stop(handles []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range handles {
		f.stopped[h]++
	}
	return nil
}

func (f *fakeLauncher) Logs(handle string, tail int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logs[handle], nil
}

func setup(t *testing.T) (*Manager, *fakeLauncher) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	f := newFake()
	return NewManager(s.DB, queue.New(s.DB), f), f
}

const devYAML = `
kind: dev
project: proj-a
name: devbox
image: pytorch:2.4-cuda
gpus: 1
ssh: true
idle_ttl_minutes: 30
volume: /data/persistent/proj-a
repo: http://git.hospital.local/proj-a/code.git
`

const trainYAML = `
kind: train
project: proj-a
name: finetune
image: pytorch:2.4-cuda
gpus: 2
nodes: 2
command: torchrun --nnodes=2 train.py
max_retry: 1
volume: /data/persistent/proj-a
`

// YAML 解析与校验。
func TestParseSpec(t *testing.T) {
	s, err := ParseSpec([]byte(devYAML))
	if err != nil {
		t.Fatal(err)
	}
	if s.Kind != "dev" || s.IdleTTL != 30 || !s.SSH {
		t.Errorf("dev 解析不符: %+v", s)
	}
	tr, err := ParseSpec([]byte(trainYAML))
	if err != nil {
		t.Fatal(err)
	}
	if tr.Nodes != 2 || tr.GPUs != 2 || tr.MaxRetry != 1 {
		t.Errorf("train 解析不符: %+v", tr)
	}
	if _, err := ParseSpec([]byte("kind: other\nproject: p\nimage: i")); err == nil {
		t.Error("非法 kind 应拒绝")
	}
	if _, err := ParseSpec([]byte("kind: dev")); err == nil {
		t.Error("缺 project/image 应拒绝")
	}
}

// dev 环境提交 → running + 可 SSH（秒级，远低于 5 分钟验收）。
func TestDevEnvironmentSSH(t *testing.T) {
	m, f := setup(t)
	start := time.Now()
	id, pos, err := m.Submit([]byte(devYAML))
	if err != nil {
		t.Fatal(err)
	}
	if pos != nil {
		t.Fatal("无配额应直接获得资源")
	}
	ssh, err := m.SSHAddr(id)
	if err != nil {
		t.Fatalf("应拿到 SSH 连接串: %v", err)
	}
	if !strings.HasPrefix(ssh, "ssh://") {
		t.Errorf("SSH 连接串不符: %s", ssh)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Minute {
		t.Errorf("超过 5 分钟验收: %v", elapsed)
	}
	if handles := f.started[id]; len(handles) != 1 {
		t.Errorf("dev 应 1 个实例: %v", handles)
	}
}

// 多机训练：nodes=2 → 2 个实例跨 2 节点（验收）。
func TestTrainMultiNode(t *testing.T) {
	m, f := setup(t)
	id, _, err := m.Submit([]byte(trainYAML))
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got["status"] != "running" {
		t.Errorf("应 running: %v", got)
	}
	if handles := f.started[id]; len(handles) != 2 {
		t.Errorf("nodes=2 应 2 个实例: %v", handles)
	}
}

// 日志可查（多机聚合）。
func TestLogsAggregated(t *testing.T) {
	m, f := setup(t)
	id, _, _ := m.Submit([]byte(trainYAML))
	handles := f.started[id]
	f.logs[handles[0]] = "rank0 epoch 1 loss 2.3"
	f.logs[handles[1]] = "rank1 epoch 1 loss 2.4"
	logs, err := m.Logs(id, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "rank0") || !strings.Contains(logs, "rank1") {
		t.Errorf("多机日志应聚合: %s", logs)
	}
}

// 空闲回收：dev 超时自动回收。
func TestIdleReclaim(t *testing.T) {
	m, f := setup(t)
	base := time.Now()
	m.NowFn = func() time.Time { return base }
	id, _, _ := m.Submit([]byte(devYAML))
	// 29 分钟：不回收
	m.NowFn = func() time.Time { return base.Add(29 * time.Minute) }
	rec, err := m.ReclaimIdle()
	if err != nil || len(rec) != 0 {
		t.Errorf("29 分钟不应回收: %v %v", rec, err)
	}
	// Touch 后重新计时
	m.Touch(id)
	m.NowFn = func() time.Time { return base.Add(50 * time.Minute) }
	rec, err = m.ReclaimIdle()
	if err != nil {
		t.Fatal(err)
	}
	// 50min 时：距 Touch（29min 时 touch？不对——Touch 在 NowFn=29min 后调用 → lastAct=29min）
	// 50-29=21min < 30 → 不回收
	if len(rec) != 0 {
		t.Errorf("Touch 后 21 分钟不应回收: %v", rec)
	}
	// 再过 10 分钟（31 分钟未活跃）→ 回收
	m.NowFn = func() time.Time { return base.Add(60 * time.Minute) }
	rec, err = m.ReclaimIdle()
	if err != nil || len(rec) != 1 {
		t.Fatalf("空闲 31 分钟应回收: %v %v", rec, err)
	}
	handles := f.started[id]
	for _, h := range handles {
		if f.stopped[h] != 1 {
			t.Errorf("实例 %s 应被停止", h)
		}
	}
	got, _ := m.Get(id)
	if got["status"] != "done" {
		t.Errorf("回收后状态应 done: %v", got["status"])
	}
}

// 训练失败自动重试（max_retry=1：失败后再拉起一次）。
func TestTrainRetryOnLaunchFailure(t *testing.T) {
	m, f := setup(t)
	// 前 1 次 Start 失败（calls=1 失败，calls=2 成功）
	f.failN["retry-test"] = 1
	spec, _ := ParseSpec([]byte(trainYAML))
	spec.MaxRetry = 1
	// 直接走内部 start（模拟队列放行）
	err := m.start("retry-test", spec, trainYAML)
	// 第一次失败触发重试；第二次成功 → 无错
	if err != nil {
		t.Fatalf("重试后应成功: %v", err)
	}
	if f.calls["retry-test"] != 2 {
		t.Errorf("应调用 Start 2 次（首次失败+重试）: %d", f.calls["retry-test"])
	}
	got, _ := m.Get("retry-test")
	if got["status"] != "running" {
		t.Errorf("重试成功后应 running: %v", got["status"])
	}
}

// 重试次数耗尽 → failed。
func TestTrainRetryExhausted(t *testing.T) {
	m, f := setup(t)
	spec, _ := ParseSpec([]byte(trainYAML))
	spec.MaxRetry = 1
	f.failN["exhaust"] = 99 // 永远失败
	err := m.start("exhaust", spec, trainYAML)
	if err == nil {
		t.Fatal("重试耗尽应报错")
	}
	got, _ := m.Get("exhaust")
	if got["status"] != "failed" {
		t.Errorf("重试耗尽应 failed: %v", got["status"])
	}
	// 调用次数 = 1 首次 + 1 重试 = 2（max_retry=1）
	if f.calls["exhaust"] != 2 {
		t.Errorf("max_retry=1 应共尝试 2 次: %d", f.calls["exhaust"])
	}
}

// Complete 成功 → done，实例停止。
func TestTrainComplete(t *testing.T) {
	m, f := setup(t)
	id, _, _ := m.Submit([]byte(trainYAML))
	if err := m.Complete(id, true); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Get(id)
	if got["status"] != "done" {
		t.Errorf("应 done: %v", got["status"])
	}
	for _, h := range f.started[id] {
		if f.stopped[h] != 1 {
			t.Errorf("实例 %s 应停止", h)
		}
	}
}

// 配额排队：dev/train 都过公平队列（F-C03 联动）。
func TestSubmitThroughQuota(t *testing.T) {
	m, _ := setup(t)
	_ = m.Q.SetQuota(queue.Quota{Project: "proj-a", MaxJobs: 1})
	id1, pos1, err := m.Submit([]byte(devYAML))
	if err != nil || pos1 != nil {
		t.Fatalf("第一个应直接运行: %v %v", pos1, err)
	}
	id2, pos2, err := m.Submit([]byte(devYAML))
	if err != nil {
		t.Fatal(err)
	}
	if pos2 == nil {
		t.Fatal("第二个应排队")
	}
	if _, ok := m.Q.PositionOf(id2); !ok {
		t.Error("第二个任务应在队列中")
	}
	_ = id1
}

// ---- F-T-03 训练环境默认安全（N1，P0）：默认 token、越权拒绝、显式关闭 ----

// 默认（无 insecure_auth）：任务运行即有 token；正确 token 通过、无/错 token 拒绝。
func TestTokenAuth_DefaultOn(t *testing.T) {
	m, _ := setup(t)
	id, _, err := m.Submit([]byte(devYAML))
	if err != nil {
		t.Fatal(err)
	}
	g, err := m.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if g["auth"] != "token" {
		t.Fatalf("默认应 token 鉴权: %v", g["auth"])
	}
	tok, _ := g["auth_token"].(string)
	if tok == "" {
		t.Fatal("应生成 auth_token")
	}
	// 正确 token
	if err := m.Authorize(id, tok); err != nil {
		t.Fatalf("正确 token 应通过: %v", err)
	}
	// 无 token
	if err := m.Authorize(id, ""); err == nil {
		t.Fatal("无 token 应拒绝")
	}
	// 错 token
	if err := m.Authorize(id, tok+"x"); err == nil {
		t.Fatal("错 token 应拒绝")
	}
	// token 落库（重启后可校验）
	var stored string
	if err := m.DB.QueryRow(`SELECT access_token FROM jobs WHERE id=?`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != tok {
		t.Fatalf("token 应落库: %s ≠ %s", stored, tok)
	}
}

// 显式 insecure_auth: true：恒通过（旧配置迁移开关）。
func TestTokenAuth_InsecureExplicitOff(t *testing.T) {
	m, _ := setup(t)
	yaml := strings.Replace(devYAML, "kind: dev", "kind: dev\ninsecure_auth: true", 1)
	id, _, err := m.Submit([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	g, _ := m.Get(id)
	if g["auth"] != "insecure" {
		t.Fatalf("显式关闭应标记 insecure: %v", g["auth"])
	}
	if err := m.Authorize(id, ""); err != nil {
		t.Fatalf("insecure 应恒通过: %v", err)
	}
	if err := m.Authorize(id, "whatever"); err != nil {
		t.Fatalf("insecure 应恒通过: %v", err)
	}
}

// token 不存在任务 / 不存在任务拒绝（信息一致，不泄漏差异）。
func TestTokenAuth_UnknownJob(t *testing.T) {
	m, _ := setup(t)
	if err := m.Authorize("job-nonexistent", "x"); err == nil {
		t.Fatal("不存在任务应拒绝")
	}
}
