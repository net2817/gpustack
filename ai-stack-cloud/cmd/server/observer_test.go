package main

import (
	"path/filepath"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
	"ai-stack-cloud/internal/trace"
)

// observer_test.go：release 观察源 monitorObserver（request_traces 现算）。
// 回归背景：旧实现读 monitor series engine.p99/<route>，该 series 无写入方恒空，
// 发布观察窗永远 no samples → min_samples 门禁恒失败（212 真机实测发现）。

func TestMonitorObserverComputesFromTraces(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "obs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ts, err := trace.NewStore(st.DB, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// 4 个成功 span（total_ms 100/200/300/400）+ 1 个错误 span
	for i, d := range []float64{400, 300, 200, 100} {
		ts.Record(trace.Span{
			TraceID: trace.NewTraceID(), TS: now.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
			Route: "r1", Model: "m1", Status: 200, TotalMs: d,
		})
	}
	ts.Record(trace.Span{
		TraceID: trace.NewTraceID(), TS: now.Add(5 * time.Second).Format(time.RFC3339),
		Route: "r1", Model: "m1", Status: 500, TotalMs: 50, ErrCode: "upstream_5xx",
	})
	if err := ts.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	obs := monitorObserver{db: st.DB}
	n, p99, errPct, err := obs.Observe("r1", now.Add(-time.Minute))
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if n != 5 {
		t.Fatalf("样本数 = %d, want 5", n)
	}
	// P99：5 个样本 → idx = int(4*0.99)=3 → 排序后第 4 大 = 300
	if p99 != 300 {
		t.Fatalf("p99 = %v, want 300", p99)
	}
	if errPct != 20 {
		t.Fatalf("errPct = %v, want 20", errPct)
	}
}

func TestMonitorObserverNoSamples(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "obs2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	obs := monitorObserver{db: st.DB}
	// 无任何 span → no samples（min_samples 门禁按失败兜底）
	if _, _, _, err := obs.Observe("ghost", time.Now().Add(-time.Minute)); err == nil {
		t.Fatal("空窗口应返回 no samples 错误")
	}
	// 窗口外旧 span 不计入
	ts, err := trace.NewStore(st.DB, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-2 * time.Hour)
	ts.Record(trace.Span{TraceID: trace.NewTraceID(), TS: old.Format(time.RFC3339), Route: "r2", Model: "m2", Status: 200, TotalMs: 10})
	_ = ts.Flush()
	if _, _, _, err := obs.Observe("r2", time.Now().Add(-time.Minute)); err == nil {
		t.Fatal("窗口外 span 不应计入")
	}
}
