package cloudgw

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// captureMeter 计量对账用。
type captureMeter struct {
	mu      sync.Mutex
	records []meterRecord
}

type meterRecord struct {
	ts, route, model, keyID, project, errCode string
	prompt, completion, cached, requests      int64
}

func (m *captureMeter) Record(ts, route, model, keyID, project string, prompt, completion, cached, requests int64, errCode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, meterRecord{ts, route, model, keyID, project, errCode, prompt, completion, cached, requests})
}

// upstream 桩：返回带 usage 的 OpenAI 响应（model = 上游真名）。
func upstream(model string, prompt, completion int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		// 上游应收到改写后的 model（served-model-name）
		if got := body["model"]; got != model {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "期望 model=" + model + "，收到 " + fmt.Sprint(got)})
			return
		}
		if strings.Contains(r.URL.Path, "embeddings") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"object": "embedding", "embedding": []float64{0.1, 0.2}}},
				"model":  model,
				"usage":  map[string]any{"prompt_tokens": prompt, "completion_tokens": 0, "prompt_tokens_details": map[string]any{"cached_tokens": 25}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-1", "object": "chat.completion", "model": model,
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": prompt, "completion_tokens": completion, "prompt_tokens_details": map[string]any{"cached_tokens": 25}},
		})
	}))
}

func cfgFor(keys []KeyConfig, routes map[string][]Target) *Config {
	return &Config{Keys: keys, Routes: routes}
}

// 基本链路：OpenAI 兼容、model 改写回路由名、usage 计量（含缓存命中）。
func TestChatCompletionE2E(t *testing.T) {
	up := upstream("qwen-8b-v2", 100, 50)
	defer up.Close()
	m := &captureMeter{}
	g, err := New(cfgFor(
		[]KeyConfig{{Key: "k1", Name: "HIS", Project: "proj-a", RPMLimit: 100}},
		map[string][]Target{"qwen-route": {{Model: "qwen-8b-v2", Weight: 100, URL: up.URL}}},
	), m)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"qwen-route","messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("应 200: %d %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatal("响应应 OpenAI 兼容 JSON")
	}
	// model 字段应回写为路由名（业务方无感知）
	if resp["model"] != "qwen-route" {
		t.Errorf("响应 model 应为路由名 qwen-route，得到 %v", resp["model"])
	}
	// 计量：路由名 + 上游真名 + usage（含缓存）
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.records) != 1 {
		t.Fatalf("应计量 1 条: %+v", m.records)
	}
	rec := m.records[0]
	if rec.route != "qwen-route" || rec.model != "qwen-8b-v2" || rec.keyID != "HIS" || rec.project != "proj-a" {
		t.Errorf("计量归属不符: %+v", rec)
	}
	if rec.prompt != 100 || rec.completion != 50 || rec.cached != 25 {
		t.Errorf("usage 计量不符（含缓存命中）: %+v", rec)
	}
}

// embeddings 端点可用。
func TestEmbeddings(t *testing.T) {
	up := upstream("embed-v1", 33, 0)
	defer up.Close()
	m := &captureMeter{}
	g, _ := New(cfgFor(
		[]KeyConfig{{Key: "k1", Name: "HIS", Project: "proj-a"}},
		map[string][]Target{"embed-route": {{Model: "embed-v1", Weight: 100, URL: up.URL}}},
	), m)
	body := `{"model":"embed-route","input":"text"}`
	r := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("embeddings 应 200: %d %s", w.Code, w.Body.String())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.records) != 1 || m.records[0].prompt != 33 || m.records[0].cached != 25 {
		t.Errorf("embeddings 计量不符: %+v", m.records)
	}
}

// 加权路由：100 次调用按 1:1 分布（±20% 容差）；响应 model 都改写回路由名。
func TestWeightedRoutingDistribution(t *testing.T) {
	upA := upstream("model-a", 1, 1)
	defer upA.Close()
	upB := upstream("model-b", 1, 1)
	defer upB.Close()
	m := &captureMeter{}
	g, _ := New(cfgFor(
		[]KeyConfig{{Key: "k1", Name: "HIS"}},
		map[string][]Target{"route": {
			{Model: "model-a", Weight: 50, URL: upA.URL},
			{Model: "model-b", Weight: 50, URL: upB.URL},
		}},
	), m)
	counts := map[string]int{}
	for i := 0; i < 100; i++ {
		body := `{"model":"route","messages":[]}`
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("X-API-Key", "k1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("#%d 应 200: %d", i, w.Code)
		}
		var resp map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if resp["model"] != "route" {
			t.Fatalf("响应 model 必须都是路由名: %v", resp["model"])
		}
		m.mu.Lock()
		counts[m.records[len(m.records)-1].model]++
		m.mu.Unlock()
	}
	a, b := counts["model-a"], counts["model-b"]
	if a+b != 100 {
		t.Fatalf("总调度数应 100: %v", counts)
	}
	if a < 30 || a > 70 || b < 30 || b > 70 {
		t.Errorf("1:1 加权分布偏差过大: a=%d b=%d", a, b)
	}
}

// 0 权重 target 不接流量；全 0 权重路由拒绝创建。
func TestZeroWeightExcluded(t *testing.T) {
	upA := upstream("model-a", 1, 1)
	defer upA.Close()
	upB := upstream("model-b", 1, 1)
	defer upB.Close()
	m := &captureMeter{}
	g, _ := New(cfgFor(
		[]KeyConfig{{Key: "k1", Name: "HIS"}},
		map[string][]Target{"route": {
			{Model: "model-a", Weight: 100, URL: upA.URL},
			{Model: "model-b", Weight: 0, URL: upB.URL}, // canary 0 权重
		}},
	), m)
	for i := 0; i < 20; i++ {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"route"}`))
		r.Header.Set("X-API-Key", "k1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		m.mu.Lock()
		if m.records[len(m.records)-1].model != "model-a" {
			t.Fatalf("0 权重 target 不应接流量: %s", m.records[len(m.records)-1].model)
		}
		m.mu.Unlock()
	}
	if _, err := New(cfgFor([]KeyConfig{{Key: "k1", Name: "HIS"}},
		map[string][]Target{"bad": {{Model: "m", Weight: 0, URL: upA.URL}}}), nil); err == nil {
		t.Error("全 0 权重路由应拒绝创建")
	}
}

// SSE 流式：透传 + 末块 usage 计量 + model 改写。
func TestStreamingSSE(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		chunk := func(s string) {
			fmt.Fprintf(w, "data: %s\n\n", s)
			f.Flush()
		}
		chunk(`{"model":"qwen-8b-v2","choices":[{"delta":{"content":"你"}}]}`)
		chunk(`{"model":"qwen-8b-v2","choices":[{"delta":{"content":"好"}}]}`)
		chunk(`{"model":"qwen-8b-v2","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
		chunk("[DONE]")
	}))
	defer up.Close()
	m := &captureMeter{}
	g, _ := New(cfgFor(
		[]KeyConfig{{Key: "k1", Name: "HIS"}},
		map[string][]Target{"route": {{Model: "qwen-8b-v2", Weight: 100, URL: up.URL}}},
	), m)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"route","stream":true}`))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("流式应 200: %d", w.Code)
	}
	respBody := w.Body.String()
	if strings.Contains(respBody, "qwen-8b-v2") {
		t.Errorf("流式响应不应泄露上游真名:\n%s", respBody)
	}
	if !strings.Contains(respBody, `"model":"route"`) {
		t.Errorf("流式响应 model 应为路由名:\n%s", respBody)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.records) != 1 || m.records[0].prompt != 10 || m.records[0].completion != 2 {
		t.Errorf("流式计量应取末块 usage: %+v", m.records)
	}
}

// SSE 跨块切断 model 字段的改写（分块边界切断匹配串）。
func TestStreamingModelRewriteAcrossChunks(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// 故意逐字节写出，制造分块切断
		f := w.(http.Flusher)
		full := []byte("data: {\"model\":\"super-long-upstream-model-name-x\",\"choices\":[]}\n\n")
		for _, b := range full {
			_, _ = w.Write([]byte{b})
			f.Flush()
		}
	}))
	defer up.Close()
	m := &captureMeter{}
	g, _ := New(cfgFor(
		[]KeyConfig{{Key: "k1", Name: "HIS"}},
		map[string][]Target{"route": {{Model: "super-long-upstream-model-name-x", Weight: 100, URL: up.URL}}},
	), m)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"route","stream":true}`))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	resp := w.Body.String()
	if strings.Contains(resp, "super-long-upstream") {
		t.Errorf("跨块切断也应完整改写: %q", resp)
	}
	if !strings.Contains(resp, `"model":"route"`) {
		t.Errorf("改写结果应完整: %q", resp)
	}
}

// 鉴权与限流（复用院端语义）。
func TestAuthAndRateLimit(t *testing.T) {
	up := upstream("m", 1, 1)
	defer up.Close()
	g, _ := New(cfgFor(
		[]KeyConfig{{Key: "k1", Name: "HIS", RPMLimit: 2}},
		map[string][]Target{"r": {{Model: "m", Weight: 1, URL: up.URL}}},
	), nil)
	req := func(key string) int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"r"}`))
		if key != "" {
			r.Header.Set("X-API-Key", key)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	if c := req(""); c != 401 {
		t.Errorf("无 Key 应 401: %d", c)
	}
	if c := req("bad"); c != 401 {
		t.Errorf("错 Key 应 401: %d", c)
	}
	if c := req("k1"); c != 200 {
		t.Errorf("有效 Key 应 200: %d", c)
	}
	if c := req("k1"); c != 200 {
		t.Errorf("限流内应 200: %d", c)
	}
	if c := req("k1"); c != 429 {
		t.Errorf("超限应 429: %d", c)
	}
}

// 不存在的路由 → 404 带可读信息；非 OpenAI 端点 → 404。
func TestUnknownRouteAndPath(t *testing.T) {
	up := upstream("m", 1, 1)
	defer up.Close()
	g, _ := New(cfgFor([]KeyConfig{{Key: "k1", Name: "HIS"}},
		map[string][]Target{"r": {{Model: "m", Weight: 1, URL: up.URL}}}), nil)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"nope"}`))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 404 || !strings.Contains(w.Body.String(), "不存在") {
		t.Errorf("未知路由应 404 带说明: %d %s", w.Code, w.Body.String())
	}
	r2 := httptest.NewRequest("GET", "/v1/models", nil)
	w2 := httptest.NewRecorder()
	g.ServeHTTP(w2, r2)
	if w2.Code != 404 {
		t.Errorf("非 OpenAI 端点应 404: %d", w2.Code)
	}
}

// Token 对账：网关计量与上游 usage 逐字节同源（误差 0%）。
func TestReconciliationExact(t *testing.T) {
	up := upstream("m", 777, 123)
	defer up.Close()
	m := &captureMeter{}
	g, _ := New(cfgFor([]KeyConfig{{Key: "k1", Name: "HIS"}},
		map[string][]Target{"r": {{Model: "m", Weight: 100, URL: up.URL}}}), m)
	for i := 0; i < 10; i++ {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"r"}`))
		r.Header.Set("X-API-Key", "k1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.records) != 10 {
		t.Fatalf("应 10 条计量: %d", len(m.records))
	}
	for _, rec := range m.records {
		// 网关取的就是引擎返回的 usage 字段：误差必须为 0（<1% 验收）
		if rec.prompt != 777 || rec.completion != 123 {
			t.Errorf("对账不符: %+v", rec)
		}
	}
}
