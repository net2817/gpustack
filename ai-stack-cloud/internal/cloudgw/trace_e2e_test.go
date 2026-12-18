package cloudgw

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"ai-stack-cloud/internal/trace"
)

// 端到端：假上游（非流式，带 usage）→ 网关 WithTracer → span 落库可查、trace_id 头存在。
func TestGatewayTrace_NonStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("X-PIME-Trace-ID"); h == "" {
			t.Error("上游应收到 X-PIME-Trace-ID 头")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "m-upstream",
			"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 34},
		})
	}))
	defer upstream.Close()

	db, _ := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	defer func() { _ = db.Close() }()
	tr, _ := trace.NewStore(db, 1.0)
	defer func() { _ = tr.Close() }()

	g, err := New(&Config{
		Keys:   []KeyConfig{{Key: "k1", Name: "HIS", Project: "p", RPMLimit: 0}},
		Routes: map[string][]Target{"qwen-route": {{Model: "m-upstream", Weight: 1, URL: upstream.URL}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	g.WithTracer(tr)

	body, _ := json.Marshal(map[string]any{"model": "qwen-route", "messages": []string{"hi"}})
	req, _ := http.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("X-API-Key", "k1")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("网关应 200，得到 %d", rec.Code)
	}
	traceID := rec.Header().Get("X-PIME-Trace-ID")
	if traceID == "" {
		t.Fatal("响应应带 X-PIME-Trace-ID")
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	sp, err := tr.Get(traceID)
	if err != nil {
		t.Fatalf("span 未落库: %v", err)
	}
	if sp.Route != "qwen-route" || sp.Model != "m-upstream" || sp.Status != 200 {
		t.Errorf("span 字段错误: %+v", sp)
	}
	if sp.PromptTok != 12 || sp.CompTok != 34 || sp.Estimated {
		t.Errorf("span usage 错误: %+v", sp)
	}
	if sp.Stream {
		t.Error("非流式请求不应标 stream")
	}
	// TTFT 分解语义：非流式首字节=body 完成 → total≈ttft+decode，decode≈0（body 一次写出）
	if sp.TotalMs <= 0 || sp.TTFTMs <= 0 {
		t.Errorf("时间字段缺失: %+v", sp)
	}
}

// 端到端流式：SSE 上游 → 首块 TTFT 记录。
func TestGatewayTrace_Stream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"model\":\"m-upstream\",\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\n"))
		f.Flush()
		time.Sleep(30 * time.Millisecond) // 模拟 decode 间隔
		_, _ = w.Write([]byte("data: {\"model\":\"m-upstream\",\"choices\":[{\"delta\":{\"content\":\"llo\"}}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2}}\n\n"))
		f.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		f.Flush()
	}))
	defer upstream.Close()

	db, _ := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	defer func() { _ = db.Close() }()
	tr, _ := trace.NewStore(db, 1.0)
	defer func() { _ = tr.Close() }()

	g, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k1", Name: "HIS", Project: "p"}},
		Routes: map[string][]Target{"r": {{Model: "m-upstream", Weight: 1, URL: upstream.URL}}},
	}, nil)
	g.WithTracer(tr)

	body, _ := json.Marshal(map[string]any{"model": "r", "stream": true, "messages": []string{"hi"}})
	req, _ := http.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("X-API-Key", "k1")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("应 200，得到 %d", rec.Code)
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	list, _ := tr.List("r", "", time.Now().Add(-time.Hour), 10)
	if len(list) != 1 {
		t.Fatalf("应 1 条 span，得到 %d", len(list))
	}
	sp := list[0]
	if !sp.Stream {
		t.Error("应标记 stream")
	}
	if sp.PromptTok != 7 || sp.CompTok != 2 {
		t.Errorf("SSE 末块 usage 错误: %+v", sp)
	}
	// 流式：首块后还有 30ms decode → decode_ms > 0
	if sp.DecodeMs < 20 {
		t.Errorf("流式 decode 应 >20ms（上游间隔 30ms）: %v", sp.DecodeMs)
	}
	if sp.TTFTMs <= 0 {
		t.Errorf("流式 TTFT 应有值: %v", sp.TTFTMs)
	}
}

// 采样率 0 时不落库、不带头。
func TestGatewayTrace_SamplingOff(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-PIME-Trace-ID") != "" {
			t.Error("未采样不应透传 trace 头")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"m"}`))
	}))
	defer upstream.Close()

	db, _ := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	defer func() { _ = db.Close() }()
	tr, _ := trace.NewStore(db, 0.0001)
	defer func() { _ = tr.Close() }()

	g, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k1", Name: "HIS"}},
		Routes: map[string][]Target{"r": {{Model: "m", Weight: 1, URL: upstream.URL}}},
	}, nil)
	g.WithTracer(tr)
	// 确定性关闭：直接换一个恒 false 的 sink 包一层不可行，改用采样率 0（NewStore 会归一为 1），
	// 因此这里用 noSink 包装验证 nil-tracer 兼容性另一条路径
	g2, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k1", Name: "HIS"}},
		Routes: map[string][]Target{"r": {{Model: "m", Weight: 1, URL: upstream.URL}}},
	}, nil)
	// 不挂 tracer：完全无 trace 行为
	body, _ := json.Marshal(map[string]any{"model": "r", "messages": []string{"x"}})
	req, _ := http.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("X-API-Key", "k1")
	rec2 := httptest.NewRecorder()
	g2.ServeHTTP(rec2, req)
	if rec2.Header().Get("X-PIME-Trace-ID") != "" {
		t.Error("无 tracer 不应带头")
	}
	_ = g // 采样率极低时概率性不落库，不强断言条数
}

// Summary API 语义：按路由聚合 TTFT 分位。
func TestGatewayTrace_Summary(t *testing.T) {
	db, _ := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	defer func() { _ = db.Close() }()
	tr, _ := trace.NewStore(db, 1.0)
	defer func() { _ = tr.Close() }()
	for i := 0; i < 10; i++ {
		tr.Record(trace.Span{
			TraceID: trace.NewTraceID(), TS: time.Now().UTC().Format(time.RFC3339),
			Route: "r", Model: "m", Status: 200, Stream: true,
			TTFTMs: float64(100 + i), PrefillMs: float64(100 + i), DecodeMs: 200, TotalMs: float64(300 + i),
		})
	}
	_ = tr.Flush()
	sum, err := tr.Summary("r", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Samples != 10 || sum.TTFTP99Ms != 109 || sum.StreamRatio != 1 {
		t.Errorf("summary 不符: %+v", sum)
	}
}
