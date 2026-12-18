package release

import (
	"encoding/json"
	"fmt"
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
	samples   int64
	p99       float64
	errPct    float64
	failFrom  int // 从第 N 次 Observe 起全部报错（模拟断流）
	failEvery int // 每第 N 次 Observe 报错（模拟间歇断流，每窗仍有成功观测）
	calls     int
}

func (f *fakeObserver) Observe(route string, from time.Time) (int64, float64, float64, error) {
	f.calls++
	if f.failEvery > 0 && f.calls%f.failEvery == 0 {
		return 0, 0, 0, contextErr
	}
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

// RecoverOrphans：孤儿发布启动收尾（全部自动回滚 + 释放同路由触发器）。
func TestRecoverOrphans(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{samples: 10})
	// 造 3 个非终态孤儿 + 1 个终态
	for _, st := range []string{StatusPending, StatusPromoting, StatusCanary} {
		r, err := o.Create("r-"+st, "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Store.DB.Exec(`UPDATE releases SET status=? WHERE id=?`, st, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	r4, err := o.Create("r-done", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Store.DB.Exec(`UPDATE releases SET status=? WHERE id=?`, StatusDone, r4.ID); err != nil {
		t.Fatal(err)
	}
	n, err := o.RecoverOrphans()
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("应收尾 3 个孤儿，得到 %d", n)
	}
	// 终态后同路由可再创建（触发器已释放）
	for _, route := range []string{"r-pending", "r-promoting", "r-canary"} {
		if _, err := o.Create(route, "m@v3", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{}); err != nil {
			t.Fatalf("孤儿收尾后 %s 应可再创建: %v", route, err)
		}
	}
}

// pending 态 Abort 直接终态（212 真机发现的同路由锁死 bug 回归）：
// pending 发布不释放同路由唯一触发器 → 后续 Create 全部被拒。
func TestAbortPendingReleasesRouteTrigger(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{samples: 10})
	r, err := o.Create("r", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != StatusPending {
		t.Fatalf("新建发布应为 pending，得到 %s", r.Status)
	}
	ab, err := o.Abort(r.ID)
	if err != nil {
		t.Fatalf("pending Abort: %v", err)
	}
	if ab.Status != StatusRolledBack {
		t.Fatalf("pending Abort 应直接终态 rolled_back，得到 %s（fail_reason=%s）", ab.Status, ab.FailReason)
	}
	// 触发器释放：同路由可再次创建
	if _, err := o.Create("r", "m@v3", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{}); err != nil {
		t.Fatalf("Abort 后同路由应可再创建: %v", err)
	}
	// rolling_back 孤儿（服务崩溃残留）同样要能被 Abort 收尾释放
	r2, err := o.Create("r2", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Store.DB.Exec(`UPDATE releases SET status='rolling_back' WHERE id=?`, r2.ID); err != nil {
		t.Fatal(err)
	}
	ab2, err := o.Abort(r2.ID)
	if err != nil {
		t.Fatalf("rolling_back Abort: %v", err)
	}
	if ab2.Status != StatusRolledBack {
		t.Fatalf("rolling_back Abort 应终态，得到 %s", ab2.Status)
	}
	if _, err := o.Create("r2", "m@v3", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{}); err != nil {
		t.Fatalf("rolling_back Abort 后同路由应可再创建: %v", err)
	}
}

// 观察源断流（流量停止 → no samples）后，窗口结束必须仍能收尾，
// 不能永远卡在观察窗（212 真机发现的死循环 bug 回归）。
// 场景①：窗口内有过成功观测，之后断流 → 用最后观测过门禁，正常 done。
func TestRun_ObserveErrorStillAdvances(t *testing.T) {
	// failEvery=2：间歇断流，每个观察窗仍有成功观测
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 80, errPct: 0, failEvery: 2})
	r, err := o.Create("r", "m@v2", []Step{{Weight: 25, ObserveS: 1}, {Weight: 100, ObserveS: 1}}, GateCfg{MinSamples: 0})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *Release, 1)
	go func() {
		rel, _ := o.Run(r.ID)
		done <- rel
	}()
	select {
	case rel := <-done:
		if rel == nil || rel.Status != StatusDone {
			t.Fatalf("断流后应按窗口收尾（终态 done），得到 %+v", rel)
		}
		calls := weights()
		if len(calls) == 0 || calls[len(calls)-1] != "r/m@v2=100:0" {
			t.Fatalf("末次权重应为全量 100:0，得到 %v", calls)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run 卡在观察窗未收尾（deadline 被 continue 跳过的死循环）")
	}
}

// 场景②：全程无样本（灰度无实例/断流）→ 快速 rolled_back，不挂死。
func TestRun_AllObserveFailsFailsFast(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{failFrom: 1}) // 全部 Observe 报错
	r, err := o.Create("r", "m@v2", []Step{{Weight: 25, ObserveS: 1}, {Weight: 100, ObserveS: 1}}, GateCfg{MinSamples: 10})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *Release, 1)
	go func() {
		rel, _ := o.Run(r.ID)
		done <- rel
	}()
	select {
	case rel := <-done:
		if rel == nil || rel.Status != StatusRolledBack {
			t.Fatalf("全程无样本应按门禁失败回滚，得到 %+v", rel)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("全程无样本时 Run 挂死在观察窗")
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

// ---- F-D1-04 发布评测门禁（N3，P1）：canary 步进前自动跑评测，不达标自动回滚 ----

// 评测通过 → 发布正常推进到 done。
func TestEvalGate_Pass(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 80})
	var called int
	o.EvalHook = func(route, newModel string) (float64, error) {
		called++
		return 92.5, nil // 高于阈值
	}
	r, err := o.Create("r", "m@v2", []Step{{Weight: 25, ObserveS: 1}, {Weight: 100, ObserveS: 1}}, GateCfg{MinPassRate: 80, MinSamples: 0})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := o.Run(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Status != StatusDone {
		t.Fatalf("评测通过应 done: %s (%s)", rel.Status, rel.FailReason)
	}
	if called < 2 {
		t.Fatalf("每步都应跑评测（2 步 ≥2 次）: %d", called)
	}
	last := weights()
	if len(last) == 0 || last[len(last)-1] != "r/m@v2=100:0" {
		t.Fatalf("末次权重应全量: %v", last)
	}
}

// 评测不达标 → 不推流量、直接回滚（fail_reason 带双阈值）。
func TestEvalGate_FailAbortsBeforeTraffic(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 80})
	o.EvalHook = func(route, newModel string) (float64, error) {
		return 65.0, nil // 低于 80
	}
	r, err := o.Create("r", "m@v2", []Step{{Weight: 25, ObserveS: 1}, {Weight: 100, ObserveS: 1}}, GateCfg{MinPassRate: 80, MinSamples: 0})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := o.Run(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Status != StatusRolledBack {
		t.Fatalf("评测不达标应回滚: %s", rel.Status)
	}
	if !strings.Contains(rel.FailReason, "pass_rate 65.0% < 80.0%") {
		t.Fatalf("fail_reason 应含双阈值: %s", rel.FailReason)
	}
	// 关键验收：无正向流量推进（rollback 复位 0:100 是安全网，允许）
	calls := weights()
	for _, c := range calls {
		// "r/m@v2=NEW:OLD" 形态；NEW>0 即推了流量
		var newW int
		if _, err := fmt.Sscanf(strings.Split(c, "=")[1], "%d", &newW); err == nil && newW > 0 {
			t.Fatalf("评测失败不应有正向权重推进: %v", calls)
		}
	}
	if len(calls) == 0 || calls[len(calls)-1] != "r/m@v2=0:100" {
		t.Fatalf("应有 rollback 复位调用: %v", calls)
	}
}

// hook 报错 → 回滚（评测基建故障也算门禁失败——发布侧不盲推）。
func TestEvalGate_HookErrorAborts(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{samples: 50, p99: 80})
	o.EvalHook = func(route, newModel string) (float64, error) {
		return 0, contextErr
	}
	r, _ := o.Create("r", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{MinPassRate: 80, MinSamples: 0})
	rel, _ := o.Run(r.ID)
	if rel.Status != StatusRolledBack || !strings.Contains(rel.FailReason, "评测门禁执行失败") {
		t.Fatalf("hook 报错应回滚: %+v", rel)
	}
}

// MinPassRate=0（默认）且 hook 已注入 → 不跑评测（向后兼容）。
func TestEvalGate_DisabledByDefault(t *testing.T) {
	o, _ := newOrch(t, &fakeObserver{samples: 50, p99: 80})
	var called int
	o.EvalHook = func(route, newModel string) (float64, error) {
		called++
		return 0, nil
	}
	r, _ := o.Create("r", "m@v2", []Step{{Weight: 100, ObserveS: 1}}, GateCfg{MinSamples: 0})
	rel, _ := o.Run(r.ID)
	if rel.Status != StatusDone {
		t.Fatalf("无 MinPassRate 应照常 done: %s", rel.Status)
	}
	if called != 0 {
		t.Fatalf("MinPassRate=0 不应调 hook: %d", called)
	}
}

// F-D1-04 评测门禁：MinPassRate>0 + EvalHook 注入时，canary 第一步前自动跑评测，
// pass_rate 低于阈值 → 不推任何流量、直接回滚（rolled_back）。
func TestRun_EvalGateBlocksPromotion(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 80, errPct: 0})
	o.EvalHook = func(route, newModel string) (float64, error) { return 40.0, nil } // 低于 60
	r, err := o.Create("qwen-route", "qwen@v2", []Step{{Weight: 5, ObserveS: 1}, {Weight: 100, ObserveS: 1}},
		GateCfg{P99Ms: 3000, ErrorRate: 0.05, MinSamples: 5, MinPassRate: 60})
	if err != nil {
		t.Fatal(err)
	}
	done, err := o.Run(r.ID)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if done.Status != StatusRolledBack {
		t.Errorf("终态应 rolled_back，得到 %s（%s）", done.Status, done.FailReason)
	}
	// 评测门禁在推流量之前 → 权重序列只应含回滚复位（newW=0），无任何晋升步进
	w := weights()
	for _, c := range w {
		if strings.HasSuffix(c, "0:100") {
			continue // 回滚复位调用
		}
		t.Errorf("评测门禁失败不应有晋升权重调用: %v", w)
	}
	if len(w) > 1 {
		t.Errorf("权重调用应仅 1 次（回滚复位），得到 %d: %v", len(w), w)
	}
	if !strings.Contains(done.FailReason, "评测门禁失败") {
		t.Errorf("失败原因应含评测门禁: %s", done.FailReason)
	}
}

// 对照：pass_rate 达标 → 正常晋升（评测门禁不误伤）
func TestRun_EvalGatePass(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 80, errPct: 0})
	o.EvalHook = func(route, newModel string) (float64, error) { return 85.0, nil }
	r, err := o.Create("qwen-route", "qwen@v2", []Step{{Weight: 5, ObserveS: 1}, {Weight: 100, ObserveS: 1}},
		GateCfg{P99Ms: 3000, ErrorRate: 0.05, MinSamples: 5, MinPassRate: 60})
	if err != nil {
		t.Fatal(err)
	}
	done, err := o.Run(r.ID)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if done.Status != StatusDone {
		t.Errorf("pass_rate 85 ≥ 60 应正常 done，得到 %s（%s）", done.Status, done.FailReason)
	}
	if w := weights(); len(w) != 3 {
		t.Errorf("应正常步进 3 次权重，得到 %v", w)
	}
}

// EvalHook 报错 → 门禁按失败处理（回滚而非跳过）
func TestRun_EvalHookError(t *testing.T) {
	o, weights := newOrch(t, &fakeObserver{samples: 50, p99: 80, errPct: 0})
	o.EvalHook = func(route, newModel string) (float64, error) { return 0, errFake{} }
	r, err := o.Create("qwen-route", "qwen@v2", []Step{{Weight: 5, ObserveS: 1}, {Weight: 100, ObserveS: 1}},
		GateCfg{P99Ms: 3000, ErrorRate: 0.05, MinSamples: 5, MinPassRate: 60})
	if err != nil {
		t.Fatal(err)
	}
	done, err := o.Run(r.ID)
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if done.Status != StatusRolledBack {
		t.Errorf("EvalHook 报错应回滚，得到 %s", done.Status)
	}
	// 权重调用只应含回滚复位（0:100）
	for _, c := range weights() {
		if !strings.HasSuffix(c, "0:100") {
			t.Errorf("评测异常不应有晋升调用: %v", weights())
		}
	}
}
