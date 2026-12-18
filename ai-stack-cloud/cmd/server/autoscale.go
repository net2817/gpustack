package main

// autoscale.go：C06 自动扩缩接线——每 10s 评估带策略的 Deployment → autoscaler.Tick → Controller.Scale。
//
// 信号源（engineSignalProvider，完整版）：
//   - QueueDepth / Running / KVUsage：抓取该部署所有 running 副本的 vLLM /metrics
//     （vllm:num_requests_waiting / vllm:num_requests_running / vllm:kv_cache_usage_perc）
//   - P99Latency：网关 trace 近 60s 的 TTFT P99（trace.Store.Summary；trace 未启用则 0）
//
// 缩容冷却 ≥10min 由 autoscaler.SetPolicy 强制（PRD 硬性）。

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ai-stack-cloud/internal/autoscaler"
	"ai-stack-cloud/internal/deployment"
	"ai-stack-cloud/internal/trace"
)

// SignalProvider 信号采集（route → autoscaler.Signal）；测试可注入。
type SignalProvider func(route string) autoscaler.Signal

// traceSignalProvider 基于网关 trace 的信号源。
func traceSignalProvider(ts *trace.Store, now time.Time) SignalProvider {
	return func(route string) autoscaler.Signal {
		var sig autoscaler.Signal
		if ts == nil {
			return sig
		}
		sum, err := ts.Summary(route, now.Add(-time.Minute))
		if err != nil || sum == nil {
			return sig
		}
		sig.P99Latency = time.Duration(sum.TTFTP99Ms * float64(time.Millisecond))
		sig.Running = sum.Samples
		return sig
	}
}

// autoscaleOnce 一轮评估：enabled 策略 → 把实际期望副本同步进 autoscaler.Policy → Tick（ScaleFunc 执行）→ 日志。
func autoscaleOnce(depCtrl *deployment.Controller, scaler *autoscaler.Scaler, sigFn SignalProvider, logf func(string, ...any)) []autoscaler.Decision {
	policies, err := depCtrl.Store.ListAutoscale()
	if err != nil {
		return nil
	}
	states := map[string]autoscaler.Signal{}
	for _, p := range policies {
		if !p.Enabled {
			continue
		}
		d, err := depCtrl.Store.Get(p.Deployment)
		if err != nil {
			continue // 部署已删除
		}
		scaler.SetPolicy(autoscaler.Policy{
			Model:           p.Deployment,
			MinReplicas:     p.MinReplicas,
			MaxReplicas:     p.MaxReplicas,
			QueueDepthHigh:  p.QueueDepthHigh,
			KVHigh:          p.KVHigh,
			P99High:         time.Duration(p.P99Ms * float64(time.Millisecond)),
			QueueLow:        p.QueueLow,
			KVLow:           p.KVLow,
			ScaleDownAfter:  time.Duration(p.ScaleDownAfterS) * time.Second,
			Cooldown:        time.Duration(p.CooldownS) * time.Second,
			CurrentReplicas: d.Spec.Replicas,
		})
		states[p.Deployment] = sigFn(p.Deployment)
	}
	if len(states) == 0 {
		return nil
	}
	ds := scaler.Tick(states)
	for _, d := range ds {
		if d.Action == "scale-up" || d.Action == "scale-down" {
			if logf != nil {
				logf("[autoscale] %s %s %d→%d：%s", d.Model, d.Action, d.From, d.To, d.Reason)
			}
		}
	}
	return ds
}

// parseVLLMMetrics 解析 vLLM Prometheus /metrics 文本，返回 (waiting, running, kvUsage 0-1)。
// 行形如：vllm:num_requests_waiting{engine="0",model_name="x"} 0.0
// 多标签/多引擎行累加（waiting/running），kv 取最大值（保守：任一副本吃紧即认为 KV 高）。
func parseVLLMMetrics(text string) (waiting, running, kvUsage float64) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndex(line, " ")
		if i < 0 {
			continue
		}
		name := line[:i]
		valStr := strings.TrimSpace(line[i+1:])
		if j := strings.Index(name, "{"); j >= 0 {
			name = name[:j]
		}
		v, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			continue
		}
		switch name {
		case "vllm:num_requests_waiting":
			waiting += v
		case "vllm:num_requests_running":
			running += v
		case "vllm:kv_cache_usage_perc":
			if v > kvUsage {
				kvUsage = v
			}
		}
	}
	return
}

// scrapeVLLMMetrics 拉取一个副本的 /metrics（超时 800ms）；失败/非 200 返回零值。
func scrapeVLLMMetrics(endpoint string) (waiting, running, kvUsage float64) {
	cl := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := cl.Get(strings.TrimRight(endpoint, "/") + "/metrics")
	if err != nil {
		return 0, 0, 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return 0, 0, 0
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, 0, 0
	}
	return parseVLLMMetrics(string(b))
}

// engineSignalProvider 完整信号源：引擎 /metrics 三指标（部署全部 running 副本汇总）+ 网关 trace P99。
func engineSignalProvider(depCtrl *deployment.Controller, traceStore *trace.Store, now time.Time) SignalProvider {
	return func(route string) autoscaler.Signal {
		var sig autoscaler.Signal
		if depCtrl != nil {
			if d, err := depCtrl.Store.Get(route); err == nil {
				for _, r := range d.Replicas {
					if r.Status != deployment.ReplicaRunning || r.Endpoint == "" {
						continue
					}
					w, run, kv := scrapeVLLMMetrics(r.Endpoint)
					sig.QueueDepth += int64(w)
					sig.Running += int64(run)
					if kv > sig.KVUsage {
						sig.KVUsage = kv
					}
				}
			}
		}
		if traceStore != nil {
			if sum, err := traceStore.Summary(route, now.Add(-time.Minute)); err == nil && sum != nil {
				sig.P99Latency = time.Duration(sum.TTFTP99Ms * float64(time.Millisecond))
			}
		}
		return sig
	}
}
