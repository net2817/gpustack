package release

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
)

func newOrch(t *testing.T, obs Observer) (*Orchestrator, func() []string) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	st, err := NewStore(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	o := &Orchestrator{
		Store:           st,
		Observer:        obs,
		Weights:         &fakeWeights{calls: &calls},
		ObserveInterval: 100 * time.Millisecond,
	}
	getCalls := func() []string { return calls }
	return o, getCalls
}

type fakeWeights struct {
	calls *[]string
}

func (f *fakeWeights) SetWeights(route, newModel string, newW, oldW int) error {
	*f.calls = append(*f.calls, sprintf(route, newModel, newW, oldW))
	return nil
}

func sprintf(route, model string, newW, oldW int) string {
	return route + "/" + model + "=" + itoa(newW) + ":" + itoa(oldW)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

// fakeObserver 窗口观测（可编程样本数）。
type fakeObserver struct {
	samples  int64
	p99      float64
	errPct   float64
	failFrom int // 从第 N 次 Observe 开始返回错误（模拟断流）
	calls    int
}

func (f *fakeObserver) Observe(route string, from time.Time) (int64, float64, float64, error) {
	f.calls++
	if f.failFrom > 0 && f.calls > f.failFrom {
		return 0, 0, 0, contextErr
	}
	return f.samples, f.p99, f.errPct, nil
}

var contextErr = errFake{}

type errFake struct{}

func (errFake) Error() string { return "observer down" }

// 全量晋升 PASS。
func TestRun_FullPromotion(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 80, errPct: 0})
	r, err := o.Create("qwen-route", "qwen@v2", []Step{{Weight: 5, ObserveS: 1}, {Weight: 100, ObserveS: 1}},
		GateCfg{P99Ms: 3000, ErrorRate: 0.05, MinSamples: 5})
	if err != nil {
		t.Fatal(err)
	}
	done, err := o.Run(r.ID)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if done.Status != StatusDone {
		t.Errorf("终态应 done: %s（%s）", done.Status, done.FailReason)
	}
	// 权重序列：5/95 → 100/0
	w := weights()
	if len(w) != 3 || !strings.HasSuffix(w[0], "=5:95") || !strings.HasSuffix(w[1], "=100:0") {
		t.Errorf("权重序列错误: %v", w)
	}
}

// 门禁失败自动回滚（p99 超基线×1.2）。
func TestRun_GateFail_Rollback(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 5000, errPct: 0})
	r, err0 := o.Create("r", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{P99Ms: 3000})
	if err0 != nil {
		t.Fatal(err0)
	}
	done, err := o.Run(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done == nil || done.Status != StatusRolledBack {
		t.Fatalf("终态应 rolled_back: %+v", done)
	}
	if !strings.Contains(done.FailReason, "p99") {
		t.Errorf("失败原因应含 p99: %s", done.FailReason)
	}
	// 回滚：基线复位 old=100
	if w := weights(); len(w) != 2 || !strings.HasSuffix(w[1], "=0:100") {
		t.Errorf("回滚权重序列错误: %v", w)
	}
}

// error_rate 门禁。
func TestRun_ErrorRateGate(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{samples: 50, p99: 100, errPct: 8.5})
	r, err0 := o.Create("r", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{ErrorRate: 0.05})
	if err0 != nil {
		t.Fatal(err0)
	}
	done, err := o.Run(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusRolledBack || !strings.Contains(done.FailReason, "error_rate") {
		t.Fatalf("error_rate 门禁应回滚: %s %s", done.Status, done.FailReason)
	}
}

// 样本不足按失败（不跳过）。
func TestRun_InsufficientSamples(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 3, p99: 80})
	r, err0 := o.Create("r", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{MinSamples: 5})
	if err0 != nil {
		t.Fatal(err0)
	}
	done, err := o.Run(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusRolledBack || !strings.Contains(done.FailReason, "样本不足") {
		t.Fatalf("样本不足应回滚: %s %s", done.Status, done.FailReason)
	}
	if w := weights(); len(w) != 2 || !strings.HasSuffix(w[1], "=0:100") {
		t.Errorf("样本不足也应回滚: %v", w)
	}
}

// 同路由唯一进行中。
func TestCreate_SingleActivePerRoute(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{samples: 10})
	if _, err := o.Create("r", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{}); err != nil {
		t.Fatal(err)
	}
	_, err := o.Create("r", "m@v3", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{})
	if err == nil || !strings.Contains(err.Error(), "同一路由") {
		t.Errorf("同路由第二个进行中发布应拒绝: %v", err)
	}
	// 不同路由不受影响
	if _, err := o.Create("r2", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{}); err != nil {
		t.Errorf("不同路由应允许: %v", err)
	}
}

// 步进校验：递增 + 末步 100。
func TestCreate_StepValidation(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{})
	if _, err := o.Create("r", "m", []Step{{Weight: 50, ObserveS: 1}, {Weight: 25, ObserveS: 1}}, GateCfg{}); err == nil {
		t.Error("递减步进应拒绝")
	}
	if _, err := o.Create("r", "m", []Step{{Weight: 50, ObserveS: 1}}, GateCfg{}); err == nil {
		t.Error("末步非 100 应拒绝")
	}
	if _, err := o.Create("r", "m", []Step{}, GateCfg{}); err == nil {
		t.Error("空 steps 应拒绝")
	}
}

// Abort 幂等回滚 + 终态拒绝。
func TestAbort(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 5})
	r, err0 := o.Create("r", "m@v2", []Step{{Weight: 5, ObserveS: 3600}, {Weight: 100, ObserveS: 3600}}, GateCfg{MinSamples: 5})
	if err0 != nil {
		t.Fatal(err0)
	}
	// 后台执行（观察窗长，测试中止）
	go func() { _, _ = o.Run(r.ID) }()
	time.Sleep(100 * time.Millisecond)
	a, err := o.Abort(r.ID)
	if err != nil {
		t.Fatalf("abort 失败: %v", err)
	}
	// Run goroutine 仍在观察窗（会再 setStatus），轮询等待稳定到终态
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := o.Get(r.ID)
		if cur.Status == StatusRolledBack {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	a, _ = o.Get(r.ID)
	if a.Status != StatusRolledBack {
		t.Errorf("abort 后应 rolled_back: %s", a.Status)
	}
	_ = weights
}

// List 倒序。
func TestList(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{})
	_, e1 := o.Create("r1", "m@v1", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{})
	_, e2 := o.Create("r2", "m@v1", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{})
	if e1 != nil || e2 != nil {
		t.Fatalf("创建失败: %v %v", e1, e2)
	}
	list, err := o.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	if list[0].Route != "r2" {
		t.Errorf("倒序错误: %s", list[0].Route)
	}
}

// JSON 序列化 roundtrip。
func TestStepsJSON(t *testing.T) {
	steps := []Step{{Weight: 5, ObserveS: 60}}
	j := marshalSteps(steps)
	back := unmarshalSteps(j)
	if len(back) != 1 || back[0].Weight != 5 || back[0].ObserveS != 60 {
		t.Errorf("roundtrip 失败: %s → %+v", j, back)
	}
	var gates GateCfg
	if err := json.Unmarshal([]byte(`{"p99_ms":3000}`), &gates); err != nil || gates.P99Ms != 3000 {
		t.Errorf("gates json: %v %+v", err, gates)
	}
}
