package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ai-stack-cloud/internal/autoscaler"
	"ai-stack-cloud/internal/deployment"
	"ai-stack-cloud/internal/store"
)

// autoscale_test.go：C06 接线——策略 → 信号 → autoscaler.Tick → Controller.Scale。

func TestAutoscaleOnceScaleUp(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "as.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dst, err := deployment.NewStore(st.DB)
	if err != nil {
		t.Fatal(err)
	}
	ctrl := &deployment.Controller{Store: dst} // 无调度器：Scale 仍更新期望副本（Reconcile 标 pending）
	if _, err := dst.Create(deployment.Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	if err := dst.SetAutoscale(deployment.AutoscalePolicy{Deployment: "qwen-prod", Enabled: true, MinReplicas: 1, MaxReplicas: 4, P99Ms: 100}); err != nil {
		t.Fatal(err)
	}
	scaler := autoscaler.New(func(model string, replicas int) error { return ctrl.Scale(model, replicas) })
	high := func(route string) autoscaler.Signal {
		return autoscaler.Signal{P99Latency: 500 * time.Millisecond, Running: 3}
	}
	ds := autoscaleOnce(ctrl, scaler, high, nil)
	if len(ds) != 1 || ds[0].Action != "scale-up" || ds[0].To != 2 {
		t.Fatalf("P99 500ms > 100ms 应扩容 1→2: %+v", ds)
	}
	if d, _ := dst.Get("qwen-prod"); d.Spec.Replicas != 2 {
		t.Fatalf("Scale 后期望副本应 2，得到 %d", d.Spec.Replicas)
	}
	// 再一轮：2→4（×2 步长，上限 4）
	ds = autoscaleOnce(ctrl, scaler, high, nil)
	if len(ds) != 1 || ds[0].To != 4 {
		t.Fatalf("第二轮应扩到 4（步长 ≤2× 上限 max）: %+v", ds)
	}
	// 第三轮：已到 max → hold
	ds = autoscaleOnce(ctrl, scaler, high, nil)
	if len(ds) != 1 || ds[0].Action != "hold" {
		t.Fatalf("到 max 应 hold: %+v", ds)
	}
	// 禁用策略 → 不评估
	_ = dst.SetAutoscale(deployment.AutoscalePolicy{Deployment: "qwen-prod", Enabled: false, MinReplicas: 1, MaxReplicas: 4, P99Ms: 100})
	if ds := autoscaleOnce(ctrl, scaler, high, nil); len(ds) != 0 {
		t.Errorf("禁用策略不应评估: %+v", ds)
	}
}

// 无 trace store 时信号为零（不误扩容）；traceSignalProvider(nil) 安全。
func TestTraceSignalProviderNil(t *testing.T) {
	fn := traceSignalProvider(nil, time.Now())
	sig := fn("any-route")
	if sig.P99Latency != 0 || sig.Running != 0 || sig.QueueDepth != 0 {
		t.Errorf("nil trace store 应零信号: %+v", sig)
	}
}

// 引擎 /metrics 解析：waiting/running 累加、kv 取最大、注释/非数值行忽略。
func TestParseVLLMMetrics(t *testing.T) {
	text := `# HELP vllm:num_requests_waiting Number of requests waiting.
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{engine="0",model_name="qwen"} 2.0
vllm:num_requests_waiting{engine="1",model_name="qwen"} 1.0
vllm:num_requests_running{engine="0",model_name="qwen"} 3.0
vllm:kv_cache_usage_perc{engine="0",model_name="qwen"} 0.42
vllm:kv_cache_usage_perc{engine="1",model_name="qwen"} 0.18
vllm:request_success_total{engine="0",finished_reason="stop",model_name="qwen"} 7.0
some_other_metric 99
garbage line
`
	w, r, kv := parseVLLMMetrics(text)
	if w != 3 || r != 3 {
		t.Errorf("waiting/running 应累加为 3/3，得到 %.1f/%.1f", w, r)
	}
	if kv < 0.419 || kv > 0.421 {
		t.Errorf("kv 应取最大 0.42，得到 %v", kv)
	}
}

// engineSignalProvider：running 副本 /metrics 汇总 + 不可达副本跳过。
func TestEngineSignalProvider(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("vllm:num_requests_waiting{engine=\"0\"} 2.0\nvllm:num_requests_running{engine=\"0\"} 4.0\nvllm:kv_cache_usage_perc{engine=\"0\"} 0.3\n"))
	}))
	defer up.Close()
	st, err := store.Open(filepath.Join(t.TempDir(), "sig.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dst, err := deployment.NewStore(st.DB)
	if err != nil {
		t.Fatal(err)
	}
	ctrl := &deployment.Controller{Store: dst}
	if _, err := dst.Create(deployment.Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	// 两个 running 副本：一个可达（2/4/0.3），一个不可达（零值）
	if _, err := dst.UpsertReplica(deployment.Replica{Deployment: "qwen-prod", Index: 0, Endpoint: up.URL, Status: deployment.ReplicaRunning, UpdatedAt: "2026-12-17T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.UpsertReplica(deployment.Replica{Deployment: "qwen-prod", Index: 1, Endpoint: "http://127.0.0.1:1", Status: deployment.ReplicaRunning, UpdatedAt: "2026-12-17T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	// starting 副本不抓
	if _, err := dst.UpsertReplica(deployment.Replica{Deployment: "qwen-prod", Index: 2, Endpoint: up.URL, Status: deployment.ReplicaStarting, UpdatedAt: "2026-12-17T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	sig := engineSignalProvider(ctrl, nil, time.Now())("qwen-prod")
	if sig.QueueDepth != 2 || sig.Running != 4 || sig.KVUsage < 0.299 || sig.KVUsage > 0.301 {
		t.Errorf("信号应为 waiting=2 running=4 kv=0.3，得到 %+v", sig)
	}
	// 不存在的部署 → 零信号
	if s2 := engineSignalProvider(ctrl, nil, time.Now())("nope"); s2.QueueDepth != 0 || s2.Running != 0 || s2.KVUsage != 0 {
		t.Errorf("未知部署应零信号: %+v", s2)
	}
}
