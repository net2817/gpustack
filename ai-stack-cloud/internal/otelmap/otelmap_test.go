package otelmap

import (
	"encoding/json"
	"strings"
	"testing"

	"ai-stack-cloud/internal/trace"
)

// otelmap_test.go：F-OB-01 验收——OTLP 导出的 span 可被第三方按 gen_ai.* 消费。

func sampleSpan() trace.Span {
	return trace.Span{
		TraceID: "0af7651916cd43dd8448eb211c802197", TS: "2026-12-18T04:00:00Z",
		Route: "med-lora", Model: "qwen2.5-0.5b-otel", KeyID: "sk-his", Project: "hospital-a",
		Status: 200, Stream: true,
		TTFTMs: 310, PrefillMs: 290, DecodeMs: 450, TotalMs: 760,
		PromptTok: 33, CompTok: 20, CachedTok: 12,
	}
}

// 核心属性齐全且值正确（第三方视角：只认 gen_ai.* 键）。
func TestMapSpan_GenAIAttributes(t *testing.T) {
	ot, err := MapSpan(sampleSpan())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, a := range ot.Attributes {
		got[a.Key] = attrValue(a.Value)
	}
	want := map[string]any{
		"gen_ai.system":                   "PRIME",
		"gen_ai.operation.name":           "chat",
		"gen_ai.request.model":            "qwen2.5-0.5b-otel",
		"gen_ai.usage.input_tokens":       int64(33),
		"gen_ai.usage.output_tokens":      int64(20),
		"gen_ai.usage.cache_read_tokens":  int64(12),
		"gen_ai.request.stream":           true,
		"error.type":                      nil, // 成功请求无 error.type
	}
	for k, v := range want {
		if v == nil {
			if _, exists := got[k]; exists && k == "error.type" {
				t.Errorf("成功请求不应有 error.type")
			}
			continue
		}
		gv, ok := got[k]
		if !ok {
			t.Errorf("缺属性 %s", k)
			continue
		}
		switch tv := v.(type) {
		case bool:
			if gb, _ := gv.(bool); gb != tv {
				t.Errorf("%s = %v, want %v", k, gv, tv)
			}
		case int64:
			if gi, _ := gv.(int64); gi != tv {
				t.Errorf("%s = %v, want %v", k, gv, tv)
			}
		case string:
			if gs, _ := gv.(string); gs != tv {
				t.Errorf("%s = %v, want %v", k, gv, tv)
			}
		}
	}
	// PRIME 私有字段仅以 prime.* / gen_ai.server.* 出现
	for k := range got {
		if strings.HasPrefix(k, "prime.") || strings.HasPrefix(k, "gen_ai.") || k == "error.type" {
			continue
		}
		t.Errorf("出现未归类属性 %s（映射表应全覆盖）", k)
	}
}

// OTLP 结构正确：traceId/spanId hex、kind=SERVER、时延进时间窗、错误码进 status。
func TestMapSpan_OTLPStructure(t *testing.T) {
	ot, err := MapSpan(sampleSpan())
	if err != nil {
		t.Fatal(err)
	}
	if len(ot.TraceID) != 32 || len(ot.SpanID) != 16 {
		t.Fatalf("traceId/spanId 长度: %s/%s", ot.TraceID, ot.SpanID)
	}
	// span_id = trace_id 后 16 hex（与 traceparent 传播一致）
	if ot.SpanID != "8448eb211c802197" {
		t.Fatalf("spanId 应取 trace_id 后 16 hex: %s", ot.SpanID)
	}
	if ot.Kind != 3 {
		t.Errorf("kind 应 SERVER(3): %d", ot.Kind)
	}
	if ot.EndTimeUnixNano-ot.StartTimeUnixNano != 760*1e6 {
		t.Errorf("时间窗应 = TotalMs: %d", ot.EndTimeUnixNano-ot.StartTimeUnixNano)
	}
	if ot.Status.Code != 0 {
		t.Errorf("200 应 Unset(0): %d", ot.Status.Code)
	}

	// 错误 span：code=Error + error.type
	es := sampleSpan()
	es.Status = 502
	es.ErrCode = "upstream_5xx"
	eot, err := MapSpan(es)
	if err != nil {
		t.Fatal(err)
	}
	if eot.Status.Code != 2 {
		t.Errorf("502 应 Error(2): %d", eot.Status.Code)
	}
	found := false
	for _, a := range eot.Attributes {
		if a.Key == "error.type" && attrString(a.Value) == "upstream_5xx" {
			found = true
		}
	}
	if !found {
		t.Error("错误 span 应带 error.type=upstream_5xx")
	}
}

// 非法 trace_id / 时间戳导出报错（不静默产出坏 span）。
func TestMapSpan_InvalidInputs(t *testing.T) {
	s := sampleSpan()
	s.TraceID = "short"
	if _, err := MapSpan(s); err == nil {
		t.Error("trace_id 非法应报错")
	}
	s.TraceID = "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	if _, err := MapSpan(s); err == nil {
		t.Error("trace_id 非 hex 应报错")
	}
	s.TraceID = "0af7651916cd43dd8448eb211c802197"
	s.TS = "not-a-time"
	if _, err := MapSpan(s); err == nil {
		t.Error("时间非法应报错")
	}
}

// Export：OTLP/JSON 可反序列化、resourceSpans 结构完整、scope 可辨识。
func TestExport_OTLPJSONShape(t *testing.T) {
	spans := []trace.Span{sampleSpan()}
	body, rs, err := Export(spans)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("OTLP/JSON 应可反序列化: %v", err)
	}
	rss, ok := doc["resourceSpans"].([]any)
	if !ok || len(rss) != 1 {
		t.Fatal("resourceSpans 应为单元素数组")
	}
	first := rss[0].(map[string]any)
	if _, ok := first["resource"]; !ok {
		t.Error("缺 resource")
	}
	ssList := first["scopeSpans"].([]any)
	if len(ssList) != 1 {
		t.Fatal("scopeSpans 应单元素")
	}
	scope := ssList[0].(map[string]any)["scope"].(map[string]any)
	if scope["name"] != "prime.otelmap" {
		t.Errorf("scope.name = %v", scope["name"])
	}
	sp := ssList[0].(map[string]any)["spans"].([]any)
	if len(sp) != 1 {
		t.Fatalf("spans 应 1 条: %d", len(sp))
	}
	if rs.ScopeSpans[0].Spans[0].TraceID != sampleSpan().TraceID {
		t.Error("traceId 应直透")
	}
}

func attrValue(v anyValue) any {
	switch {
	case v.StringValue != nil:
		return *v.StringValue
	case v.IntValue != nil:
		return *v.IntValue
	case v.DoubleValue != nil:
		return *v.DoubleValue
	case v.BoolValue != nil:
		return *v.BoolValue
	}
	return nil
}

func attrString(v anyValue) string {
	if v.StringValue != nil {
		return *v.StringValue
	}
	return ""
}
