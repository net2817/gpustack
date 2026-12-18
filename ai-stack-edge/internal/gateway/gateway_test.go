package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-stack/internal/usage"
)

func cfgFor(t *testing.T, upstream string, keys []KeyConfig) *Config {
	t.Helper()
	return &Config{
		Listen: ":8000", Upstream: upstream, TenantID: "hospital-A",
		UsageDB: filepath.Join(t.TempDir(), "usage.db"),
		Keys:    keys,
	}
}

// ---------- 上游桩 ----------

// openaiStub 返回 OpenAI 形状响应（可带 usage），并回显收到的鉴权头。
func openaiStub(t *testing.T, withUsage bool, headerSink *map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if headerSink != nil {
			(*headerSink)["X-API-Key"] = r.Header.Get("X-API-Key")
			(*headerSink)["Authorization"] = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Model-Name", "qwen2.5-0.5b-instruct")
		body := map[string]any{
			"id": "cmpl-1", "object": "chat.completion",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "你好，我是推理结果。"}}},
		}
		if withUsage {
			body["usage"] = map[string]any{"prompt_tokens": 42, "completion_tokens": 17}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
}

// sseStub 流式响应：末块带 usage（include_usage 语义）。
func sseStub(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		chunk := func(payload string) {
			fmt.Fprintf(w, "data: %s\n\n", payload)
			f.Flush()
		}
		chunk(`{"choices":[{"delta":{"content":"你"}}]}`)
		chunk(`{"choices":[{"delta":{"content":"好"}}]}`)
		chunk(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
		chunk("[DONE]")
	}))
}

// ---------- 鉴权 ----------

func TestMissingKeyRejected(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS", RPMLimit: 0}}), nil)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("无 Key 应 401，得到 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "缺少 API Key") {
		t.Errorf("错误信息应明确: %s", w.Body.String())
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS"}}), nil)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "wrong-key")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("未知 Key 应 401，得到 %d", w.Code)
	}
}

func TestBearerKeyAccepted(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS"}}), nil)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Bearer 有效 Key 应 200，得到 %d: %s", w.Code, w.Body.String())
	}
}

// 鉴权头不透传上游（终端 Key 只在网关侧校验）。
func TestUpstreamHeaderStripped(t *testing.T) {
	sink := map[string]string{}
	up := openaiStub(t, true, &sink)
	defer up.Close()
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "secret-key", Name: "HIS"}}), nil)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "secret-key")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if sink["X-API-Key"] != "" || sink["Authorization"] != "" {
		t.Errorf("鉴权头应被剥离，上游收到: %+v", sink)
	}
}

// ---------- 计量 ----------

func meterStore(t *testing.T) *usage.Store {
	t.Helper()
	s, err := usage.OpenStore(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMeteringFromUsageField(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	s := meterStore(t)
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS"}}), s)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)

	evs, _ := s.ByTenant("hospital-A")
	if len(evs) != 1 {
		t.Fatalf("应记录 1 条用量，得到 %d", len(evs))
	}
	e := evs[0]
	if e.PromptTokens != 42 || e.CompletionToken != 17 {
		t.Errorf("计量应取上游 usage: prompt=%d completion=%d", e.PromptTokens, e.CompletionToken)
	}
	if e.APIKeyID != "HIS" || e.ErrorCode != "" {
		t.Errorf("计量归属与状态不符: %+v", e)
	}
}

// 无 usage 字段 → 字节估算（请求仍计量，不丢数）。
func TestMeteringEstimateWithoutUsage(t *testing.T) {
	up := openaiStub(t, false, nil)
	defer up.Close()
	s := meterStore(t)
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS"}}), s)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	evs, _ := s.ByTenant("hospital-A")
	if len(evs) != 1 {
		t.Fatalf("应记录 1 条用量，得到 %d", len(evs))
	}
	if evs[0].CompletionToken == 0 {
		t.Error("无 usage 时应按字节估算出非零 completion tokens")
	}
}

// 流式：SSE 末块 usage 计量。
func TestMeteringStreaming(t *testing.T) {
	up := sseStub(t)
	defer up.Close()
	s := meterStore(t)
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS"}}), s)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("流式应 200: %d", w.Code)
	}
	evs, _ := s.ByTenant("hospital-A")
	if len(evs) != 1 || evs[0].PromptTokens != 10 || evs[0].CompletionToken != 2 {
		t.Errorf("流式计量应取末块 usage: %+v", evs)
	}
}

// 失败请求（4xx/5xx）也计量，带错误码。
func TestMeteringErrorRequest(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "engine boom", http.StatusInternalServerError)
	}))
	defer up.Close()
	s := meterStore(t)
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS"}}), s)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	evs, _ := s.ByTenant("hospital-A")
	if len(evs) != 1 || evs[0].ErrorCode != "HTTP500" {
		t.Errorf("失败请求应计量并带错误码: %+v", evs)
	}
}

// ---------- 限流 ----------

func TestRateLimit429(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS", RPMLimit: 2}}), nil)
	for i := 0; i < 2; i++ {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
		r.Header.Set("X-API-Key", "k1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("前 2 个请求应通过: #%d → %d", i+1, w.Code)
		}
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("第 3 个请求应 429，得到 %d", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("429 应带 Retry-After")
	}
	if !strings.Contains(w.Body.String(), "每分钟上限 2") {
		t.Errorf("429 信息应可读: %s", w.Body.String())
	}
}

// 各 Key 独立限流（多系统互不影响）。
func TestRateLimitPerKey(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{
		{Key: "k1", Name: "HIS", RPMLimit: 1},
		{Key: "k2", Name: "EMR", RPMLimit: 100},
	}), nil)
	// HIS 用掉额度
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("HIS 首请求应通过: %d", w.Code)
	}
	// EMR 不受影响
	r2 := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r2.Header.Set("X-API-Key", "k2")
	w2 := httptest.NewRecorder()
	g.ServeHTTP(w2, r2)
	if w2.Code != 200 {
		t.Errorf("EMR 应不受 HIS 限流影响: %d", w2.Code)
	}
	// HIS 再请求 → 429
	r3 := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r3.Header.Set("X-API-Key", "k1")
	w3 := httptest.NewRecorder()
	g.ServeHTTP(w3, r3)
	if w3.Code != http.StatusTooManyRequests {
		t.Errorf("HIS 第 2 个请求应 429: %d", w3.Code)
	}
}

// 窗口滑过后恢复。
func TestRateLimitWindowSlides(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	cfg := cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS", RPMLimit: 1}})
	g, _ := New(cfg, nil)
	now := time.Now()
	g.nowFn = func() time.Time { return now }
	req := func() int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
		r.Header.Set("X-API-Key", "k1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	if c := req(); c != 200 {
		t.Fatalf("首个请求应 200: %d", c)
	}
	if c := req(); c != 429 {
		t.Fatalf("窗口内第 2 个请求应 429: %d", c)
	}
	now = now.Add(61 * time.Second)
	if c := req(); c != 200 {
		t.Errorf("窗口滑过后应恢复 200: %d", c)
	}
}

// ---------- 配置 ----------

func TestLoadConfigRejectsDuplicateKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	content := `
listen: ":8000"
upstream: "http://127.0.0.1:9999"
tenant_id: hospital-A
keys:
  - key: "dup-key"
    name: "HIS"
  - key: "dup-key"
    name: "EMR"
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "重复") {
		t.Errorf("重复 Key 应拒绝: %v", err)
	}
}

func TestLoadConfigRejectsEmptyKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	if err := os.WriteFile(path, []byte("listen: \":8000\"\nupstream: \"http://x\"\nkeys: []\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Error("空 keys 应拒绝")
	}
}

// ---------- 并发 ----------

func TestConcurrentRequests(t *testing.T) {
	up := openaiStub(t, true, nil)
	defer up.Close()
	s := meterStore(t)
	g, _ := New(cfgFor(t, up.URL, []KeyConfig{{Key: "k1", Name: "HIS"}}), s)
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
			r.Header.Set("X-API-Key", "k1")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
		}()
	}
	wg.Wait()
	evs, _ := s.ByTenant("hospital-A")
	if len(evs) != 30 {
		t.Errorf("30 并发应全数计量，得到 %d", len(evs))
	}
}
