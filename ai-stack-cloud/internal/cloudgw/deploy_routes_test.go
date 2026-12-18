package cloudgw

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// deploy_routes_test.go：Deployment 控制器动态路由（SetRouteTargets / DeleteRoute）。

func TestSetRouteTargetsDynamic(t *testing.T) {
	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"m","choices":[{"message":{"role":"assistant","content":"from-up1"}}]}`))
	}))
	defer up1.Close()
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c2","object":"chat.completion","model":"m","choices":[{"message":{"role":"assistant","content":"from-up2"}}]}`))
	}))
	defer up2.Close()

	// 空路由也能建网关（Deployment 动态挂载的前提）
	g, err := New(&Config{Keys: []KeyConfig{{Key: "k1", Name: "biz"}}}, nil)
	if err != nil {
		t.Fatalf("空路由建网关应成功: %v", err)
	}
	call := func(model string) (int, string) {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer k1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	// 路由不存在 → 404
	if code, _ := call("qwen-prod"); code != 404 {
		t.Fatalf("未挂路由应 404，得到 %d", code)
	}
	// 挂载 2 副本
	if err := g.SetRouteTargets("qwen-prod", []Target{
		{Model: "qwen-prod", Weight: 100, URL: up1.URL},
		{Model: "qwen-prod", Weight: 100, URL: up2.URL},
	}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for i := 0; i < 30; i++ {
		code, body := call("qwen-prod")
		if code != 200 {
			t.Fatalf("挂载后应 200，得到 %d %s", code, body)
		}
		if strings.Contains(body, "from-up1") {
			seen["u1"]++
		} else if strings.Contains(body, "from-up2") {
			seen["u2"]++
		}
	}
	if seen["u1"] == 0 || seen["u2"] == 0 {
		t.Errorf("两副本都应分到流量（加权随机）: %v", seen)
	}
	// 缩到 1：只剩 up1
	if err := g.SetRouteTargets("qwen-prod", []Target{{Model: "qwen-prod", Weight: 100, URL: up1.URL}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if _, body := call("qwen-prod"); !strings.Contains(body, "from-up1") {
			t.Fatalf("缩到 1 后不应再到 up2: %s", body)
		}
	}
	// 缩到 0：空 targets = 删路由 → 404
	if err := g.SetRouteTargets("qwen-prod", nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := call("qwen-prod"); code != 404 {
		t.Fatalf("删路由后应 404，得到 %d", code)
	}
	// 非法 targets 拒绝
	if err := g.SetRouteTargets("qwen-prod", []Target{{Model: "qwen-prod", Weight: 0, URL: up1.URL}}); err == nil {
		t.Error("全 0 权重应拒绝")
	}
	if err := g.SetRouteTargets("qwen-prod", []Target{{Model: "", Weight: 1, URL: up1.URL}}); err == nil {
		t.Error("空 model 应拒绝")
	}
}

// 运行期 Key / Adapter 管理（控制台界面接入）。
func TestRuntimeKeysAndAdapters(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"m","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer up.Close()
	g, err := New(&Config{Keys: []KeyConfig{{Key: "k1", Name: "初始"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.SetRouteTargets("qwen", []Target{{Model: "qwen", Weight: 100, URL: up.URL}}); err != nil {
		t.Fatal(err)
	}
	call := func(key, model string) int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	// 新 Key：未注册 401 → Upsert 后 200 → 删除后 401
	if code := call("k2", "qwen"); code != 401 {
		t.Fatalf("未注册 Key 应 401，得到 %d", code)
	}
	if err := g.UpsertKey(KeyConfig{Key: "k2", Name: "新业务", Project: "p2", RPMLimit: 100}); err != nil {
		t.Fatal(err)
	}
	if code := call("k2", "qwen"); code != 200 {
		t.Fatalf("Upsert 后应 200，得到 %d", code)
	}
	keys := g.ListKeys()
	if len(keys) != 2 {
		t.Fatalf("应 2 个 Key，得到 %d", len(keys))
	}
	if err := g.DeleteKey("k2"); err != nil {
		t.Fatal(err)
	}
	if code := call("k2", "qwen"); code != 401 {
		t.Fatalf("删除后应 401，得到 %d", code)
	}
	if err := g.UpsertKey(KeyConfig{}); err == nil {
		t.Error("空 key 应拒绝")
	}
	// Adapter：基路由不存在拒绝；注册后 model=adapter 走基路由；删除后 404
	if err := g.UpsertAdapter("lora-x", "nope"); err == nil {
		t.Error("基路由不存在应拒绝")
	}
	if err := g.UpsertAdapter("lora-x", "qwen"); err != nil {
		t.Fatal(err)
	}
	if code := call("k1", "lora-x"); code != 200 {
		t.Fatalf("adapter 注册后应 200，得到 %d", code)
	}
	if len(g.ListAdapters()) != 1 {
		t.Errorf("应有 1 个 adapter: %v", g.ListAdapters())
	}
	if err := g.DeleteAdapter("lora-x"); err != nil {
		t.Fatal(err)
	}
	if code := call("k1", "lora-x"); code != 404 {
		t.Fatalf("adapter 删除后应 404，得到 %d", code)
	}
}
