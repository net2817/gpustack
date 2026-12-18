package bench

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// bench_test.go：F-O-04 验收——压测产出 TTFT/P99/吞吐/错误率 报告（发布挂单数据源）。

// 慢上游：200ms 延迟 + usage（comp tokens=10）。
func slowUpstream(t *testing.T, failEvery int) *httptest.Server {
	var count int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&count, 1)
		if failEvery > 0 && n%int64(failEvery) == 0 {
			w.WriteHeader(500)
			return
		}
		time.Sleep(200 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-1", "object": "chat.completion", "model": "m1",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 10},
		})
	}))
}

// 正常压测：并发 2 × 1s → 报告指标齐全且合理。
func TestRunReport(t *testing.T) {
	up := slowUpstream(t, 0)
	defer up.Close()
	b := New()
	rep, err := b.Run(Config{
		Endpoint: up.URL + "/v1/chat/completions", APIKey: "k", Model: "m1",
		Concurrency: 2, Duration: 1 * time.Second, MaxTokens: 32, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Requests < 4 { // 2 并发 × 1s / 0.2s ≈ 10 请求
		t.Fatalf("请求过少: %d", rep.Requests)
	}
	if rep.ErrorPct != 0 {
		t.Fatalf("无故障上游错误率应 0: %v", rep.ErrorPct)
	}
	if rep.TTFTP99Ms < 200 {
		t.Fatalf("TTFT P99 应 ≥200ms: %v", rep.TTFTP99Ms)
	}
	if rep.TokensPerS <= 0 {
		t.Fatalf("吞吐应 >0: %v", rep.TokensPerS)
	}
	if rep.TotalP99Ms < rep.TTFTP99Ms {
		t.Fatalf("total P99 应 ≥ TTFT P99: %v/%v", rep.TotalP99Ms, rep.TTFTP99Ms)
	}
}

// 错误率统计：每 2 个请求 1 个 500 → ErrorPct ≈50%。
func TestRunErrorRate(t *testing.T) {
	up := slowUpstream(t, 2)
	defer up.Close()
	b := New()
	rep, err := b.Run(Config{
		Endpoint: up.URL + "/v1/chat/completions", APIKey: "k", Model: "m1",
		Concurrency: 1, Duration: 1500 * time.Millisecond, MaxTokens: 32, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Requests < 3 {
		t.Fatalf("样本过少: %d", rep.Requests)
	}
	if rep.ErrorPct < 30 || rep.ErrorPct > 70 {
		t.Fatalf("错误率应 ~50%%: %v", rep.ErrorPct)
	}
}

// 配置校验。
func TestConfigValidation(t *testing.T) {
	b := New()
	if _, err := b.Run(Config{Model: "m"}); err == nil {
		t.Fatal("缺 endpoint 应拒绝")
	}
	if _, err := b.Run(Config{Endpoint: "http://x"}); err == nil {
		t.Fatal("缺 model 应拒绝")
	}
}
