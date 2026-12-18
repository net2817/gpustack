package cloudgw

import (
	"bytes"
	"net/http/httptest"
	"testing"
	"time"
)

// 回归：模型名改写使 body 变长（路由名 > 上游 served 名）时，上游 Content-Length
// 已随响应头透传，写出超限曾导致 Go net/http 中止整个响应（客户端 0 字节 IncompleteRead）。
// 修复：recorder.WriteHeader 非流式删除透传的 Content-Length（走 chunked）。
// 本测试锁行为：改写变长后写出完整、路由名替换正确、Write 不短写。
func TestRecorderRewriteLongerBody(t *testing.T) {
	upstreamBody := []byte(`{"id":"x","model":"otel","choices":[{"message":{"content":"hi"}}]}`)
	hj := httptest.NewRecorder()
	hj.Header().Set("Content-Type", "application/json")
	rec := &recorder{w: hj, g: &Gateway{nowFn: time.Now}, route: "qwen2.5-0.5b-instruct-longer-name", target: &Target{Model: "otel"}}

	rec.WriteHeader(200) // 修复点在此触发：非流式删除 Content-Length
	n, err := rec.Write(upstreamBody)
	if err != nil || n != len(upstreamBody) {
		t.Fatalf("Write 短写/错误: n=%d err=%v", n, err)
	}
	rec.finish()

	written := hj.Body.Bytes()
	if !bytes.Contains(written, []byte(`"model":"qwen2.5-0.5b-instruct-longer-name"`)) {
		t.Fatalf("改写后缺路由名: %s", written)
	}
	if bytes.Contains(written, []byte(`"model":"otel"`)) {
		t.Fatalf("上游模型名未替换: %s", written)
	}
	if len(written) != len(upstreamBody)-len(`"otel"`)+len(`"qwen2.5-0.5b-instruct-longer-name"`) {
		t.Fatalf("改写后长度不符: %d", len(written))
	}
}

// 对照：改写变短（med-lora < 上游名）同样完整。
func TestRecorderRewriteShorterBody(t *testing.T) {
	upstreamBody := []byte(`{"id":"x","model":"qwen2.5-0.5b-otel","choices":[{"message":{"content":"hi"}}]}`)
	hj := httptest.NewRecorder()
	hj.Header().Set("Content-Type", "application/json")
	rec := &recorder{w: hj, g: &Gateway{nowFn: time.Now}, route: "med-lora", target: &Target{Model: "qwen2.5-0.5b-otel"}}
	rec.WriteHeader(200)
	if _, err := rec.Write(upstreamBody); err != nil {
		t.Fatalf("Write: %v", err)
	}
	rec.finish()
	if !bytes.Contains(hj.Body.Bytes(), []byte(`"model":"med-lora"`)) {
		t.Fatalf("改写后缺 med-lora: %s", hj.Body.String())
	}
}
