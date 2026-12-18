package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGenericWebhook(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	n := New(Config{Channels: []ChannelConfig{{Type: "webhook", URL: srv.URL}}})
	a := Alert{TS: "2026-12-16T07:00:00Z", Rule: "gpu-temp-high", Series: "gpu.temp/n1/0",
		Value: 88, Threshold: 85, Severity: "warning", Message: "温度超阈值"}
	if err := n.Notify(context.Background(), a); err != nil {
		t.Fatalf("webhook 通知失败: %v", err)
	}
	inner, ok := got["alert"].(map[string]any)
	if !ok || inner["rule"] != "gpu-temp-high" || inner["resolved"] != false {
		t.Errorf("webhook 载荷错误: %+v", got)
	}
}

func TestWecomAndDing(t *testing.T) {
	var mu sync.Mutex
	paths := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths[r.URL.Path]++
		mu.Unlock()
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	n := New(Config{Channels: []ChannelConfig{
		{Type: "wecom", URL: srv.URL + "/wecom?key=x"},
		{Type: "dingtalk", URL: srv.URL + "/ding?access_token=y", Secret: "sec123"},
		{Type: "feishu", URL: srv.URL + "/feishu"},
	}})
	if err := n.Notify(context.Background(), Alert{Rule: "r", Series: "s", Value: 1, Threshold: 0, Severity: "critical", TS: "t"}); err != nil {
		t.Fatalf("IM 通知失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if paths["/wecom"] != 1 || paths["/ding"] != 1 || paths["/feishu"] != 1 {
		t.Errorf("三通道应各收到 1 次: %v", paths)
	}
}

func TestDingSign(t *testing.T) {
	// 钉钉签名 URL 应含 timestamp 与 sign
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sign") == "" || r.URL.Query().Get("timestamp") == "" {
			t.Errorf("钉钉签名参数缺失: %s", r.URL.RawQuery)
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	n := New(Config{Channels: []ChannelConfig{{Type: "dingtalk", URL: srv.URL + "/ding", Secret: "sec"}}})
	if err := n.Notify(context.Background(), Alert{Rule: "r", TS: "t"}); err != nil {
		t.Fatal(err)
	}
}

func TestRateLimit_Dedupe(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(200)
	}))
	defer srv.Close()
	n := New(Config{Channels: []ChannelConfig{{Type: "webhook", URL: srv.URL}}})
	a := Alert{Rule: "same-rule", TS: "t"}
	_ = n.Notify(context.Background(), a)
	_ = n.Notify(context.Background(), a) // 60s 内同规则去重
	if hits != 1 {
		t.Errorf("同规则 60s 内应去重，实际 %d 次", hits)
	}
	// 恢复通知不去重
	a.Resolved = true
	_ = n.Notify(context.Background(), a)
	if hits != 2 {
		t.Errorf("恢复通知不应去重: %d", hits)
	}
}

func TestRetry_Backoff(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(500)
	}))
	defer srv.Close()
	// 直接调 sendWithRetry 验证 3 次重试（真实退避 1+2s → 测试用短通道超时）
	n := New(Config{Channels: []ChannelConfig{{Type: "webhook", URL: srv.URL}}})
	err := n.sendWithRetry(context.Background(), ChannelConfig{Type: "webhook", URL: srv.URL},
		Alert{Rule: "r", TS: "t"})
	if err == nil {
		t.Fatal("500 应报错")
	}
	if hits != 3 {
		t.Errorf("应重试 3 次，得到 %d", hits)
	}
}

func TestMultiChannel_PartialFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	n := New(Config{Channels: []ChannelConfig{
		{Type: "webhook", URL: srv.URL},
		{Type: "webhook", URL: "http://127.0.0.1:1/unreachable"}, // 必失败
	}})
	err := n.Notify(context.Background(), Alert{Rule: "r", TS: "t"})
	if err == nil || !strings.Contains(err.Error(), "1/2 通道") {
		t.Errorf("部分失败应聚合报错: %v", err)
	}
}

func TestLoad_Validation(t *testing.T) {
	if _, err := Load([]byte(`{"channels":[]}`)); err == nil {
		t.Error("空通道应报错")
	}
	if _, err := Load([]byte(`{"channels":[{"type":"webhook"}]}`)); err == nil {
		t.Error("缺 url 应报错")
	}
	c, err := Load([]byte(`{"channels":[{"type":"wecom","url":"https://x"},{"type":"dingtalk","url":"https://y","secret":"s"}]}`))
	if err != nil || len(c.Channels) != 2 {
		t.Errorf("合法配置应通过: %v %v", c, err)
	}
}

func TestUnknownChannel(t *testing.T) {
	n := New(Config{Channels: []ChannelConfig{{Type: "sms", URL: "http://x"}}})
	if err := n.Notify(context.Background(), Alert{Rule: "r", TS: "t"}); err == nil || !strings.Contains(err.Error(), "未知通道") {
		t.Errorf("未知通道应报错: %v", err)
	}
	_ = time.Now
}
