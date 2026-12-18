package cloudgw

// lora_route_test.go：N-6 LoRA 回注路由。
// 请求 model=adapter 名 → 路由按基模型选 target，上游 model 字段=adapter 名，
// 响应回显 adapter 名不被改写；计量 route 记 adapter 名；配置校验拒绝悬空基路由。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdapterRouting(t *testing.T) {
	// 上游：只接受 adapter 名（vLLM --lora-modules 语义），响应回显 adapter 名
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if got := body["model"]; got != "med-lora" {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "期望 model=med-lora，收到 " + toString(got)})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-lora", "object": "chat.completion", "model": "med-lora",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 5, "prompt_tokens_details": map[string]any{"cached_tokens": 0}},
		})
	}))
	defer up.Close()

	g, err := New(&Config{
		Keys:   []KeyConfig{{Key: "k1", Name: "biz", Project: "p1", RPMLimit: 0}},
		Routes: map[string][]Target{"qwen3": {{Model: "qwen3-8b", Weight: 1, URL: up.URL}}},
		// adapter 名 → 基模型路由
		Adapters: map[string]string{"med-lora": "qwen3"},
	}, &captureMeter{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	body := `{"model":"med-lora","stream":false,"messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("adapter 请求 %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Model string `json:"model"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应非 JSON: %v", err)
	}
	// 响应 model 保持 adapter 名（业务方请求什么回什么）
	if resp.Model != "med-lora" {
		t.Errorf("响应 model=%s，期望 med-lora", resp.Model)
	}
	if resp.Usage.PromptTokens != 12 || resp.Usage.CompletionTokens != 5 {
		t.Errorf("usage 不符: %+v", resp.Usage)
	}
}

// TestAdapterUnknownBaseRouteRejected 配置校验：adapter 指向不存在的路由要拒绝。
func TestAdapterUnknownBaseRouteRejected(t *testing.T) {
	_, err := New(&Config{
		Keys:     []KeyConfig{{Key: "k1", Name: "biz", Project: "p1"}},
		Routes:   map[string][]Target{"a": {{Model: "m", Weight: 1, URL: "http://127.0.0.1:1"}}},
		Adapters: map[string]string{"med-lora": "ghost-route"},
	}, &captureMeter{})
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Errorf("悬空基路由应拒绝: %v", err)
	}
}

// TestUnknownAdapterModelFallsThrough 非 adapter 的未知 model 仍走原路径报路由不存在。
func TestUnknownAdapterModelFallsThrough(t *testing.T) {
	g, err := New(&Config{
		Keys:     []KeyConfig{{Key: "k1", Name: "biz", Project: "p1"}},
		Routes:   map[string][]Target{"qwen3": {{Model: "qwen3-8b", Weight: 1, URL: "http://127.0.0.1:1"}}},
		Adapters: map[string]string{"med-lora": "qwen3"},
	}, &captureMeter{})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"no-such"}`))
	r.Header.Set("X-API-Key", "k1")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Errorf("未知路由应 404，得到 %d", w.Code)
	}
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}
