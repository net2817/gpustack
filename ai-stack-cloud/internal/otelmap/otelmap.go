// Package otelmap 实现自研 trace span → OTel GenAI 语义约定（gen_ai.*）映射与导出
// （PRD F-OB-01，N1 第一批 P0；semconv 对齐 open-telemetry/semantic-conventions-genai）。
//
// 设计立场（PRD 张力 T6 处置）：自研 trace 格式降级为**内部存储格式**；对外消费面
// 统一为 gen_ai.* 属性 + OTLP/JSON（v1 导出形）——第三方（Grafana/Collector/Phoenix）
// 无需理解 PRIME 私有字段即可消费。
//
// 属性映射（semconv-genai v0.1.0 核心集）：
//
//	PRIME Span                  → gen_ai.* 属性
//	────────────────────────────────────────────────────────────
//	Model                       → gen_ai.request.model / gen_ai.response.model
//	KeyID+Project               → gen_ai.request.user（agent/租户身份语义，脱敏：仅 Key 名+项目）
//	Stream                      → gen_ai.operation.name（chat + stream 细节走 span name 后缀）
//	PromptTok                   → gen_ai.usage.input_tokens
//	CompTok                     → gen_ai.usage.output_tokens
//	CachedTok                   → gen_ai.usage.cache_read_tokens（semconv 1.x 命名）
//	TTFTMs                      → gen_ai.server.ttft（自定义但带 gen_ai. 前缀；server 侧 span 属性）
//	PrefillMs/DecodeMs          → gen_ai.server.prefill / gen_ai.server.decode
//	TotalMs                     → duration_nanos（OTLP span 自身字段，非属性）
//	Status                      → status.code（2xx=Unset/Ok；>=4xx=Error + error.type=http_<code>）
//	ErrCode                     → error.type（上游错误码直透）
//	TraceID                     → trace_id（OTLP 16 字节 hex 直透）
//
// 导出形：OTLP/JSON（0.4 导出规范，Collector OTLP/http 接收即可用；grpc 导出 P2）。
package otelmap

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"ai-stack-cloud/internal/trace"
)

// Attribute OTLP span 属性（anyValue 形）。
type Attribute struct {
	Key   string  `json:"key"`
	Value anyValue `json:"value"`
}

type anyValue struct {
	StringValue *string  `json:"stringValue,omitempty"`
	IntValue    *int64   `json:"intValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
}

// ResourceSpans OTLP/JSON ExportTraceServiceRequest 的最小可用切片（resource → scopeSpans → spans）。
type ResourceSpans struct {
	Resource struct {
		Attributes []Attribute `json:"attributes"`
	} `json:"resource"`
	ScopeSpans []struct {
		Scope struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"scope"`
		Spans []OTLPSpan `json:"spans"`
	} `json:"scopeSpans"`
}

// OTLPSpan 单条导出 span（OTLP/JSON 字段名）。
type OTLPSpan struct {
	TraceID      string      `json:"traceId"`      // 16 字节 hex
	SpanID       string      `json:"spanId"`       // 8 字节 hex（trace_id 后 16 hex 的前 16 hex）
	Name         string      `json:"name"`
	Kind         int         `json:"kind"`         // 3 = SERVER
	StartTimeUnixNano uint64 `json:"startTimeUnixNano"`
	EndTimeUnixNano   uint64 `json:"endTimeUnixNano"`
	Attributes   []Attribute `json:"attributes"`
	Status       struct {
		Code int    `json:"code"` // 0=Unset 2=Error
	} `json:"status"`
}

// spanIDFromTrace PRIME 网关以 trace_id 后 16 hex 作为 traceparent span_id（gateway.go 传播逻辑）；
// 导出时保持同一 span_id，引擎侧 span 才能并排关联。
func spanIDFromTrace(traceID string) string {
	if len(traceID) < 32 {
		traceID = fmt.Sprintf("%032s", traceID)
	}
	return traceID[16:32]
}

// attrsOf PRIME span → gen_ai.* 属性序列（完整映射；Estimated 亦导出便于消费侧识别估算口径）。
func attrsOf(s trace.Span) []Attribute {
	str := func(v string) *string { return &v }
	i64 := func(v int64) *int64 { return &v }
	f64 := func(v float64) *float64 { return &v }
	b := func(v bool) *bool { return &v }

	attrs := []Attribute{
		{Key: "gen_ai.system", Value: anyValue{StringValue: str("PRIME")}},
		{Key: "gen_ai.operation.name", Value: anyValue{StringValue: str("chat")}},
		{Key: "gen_ai.request.model", Value: anyValue{StringValue: str(s.Model)}},
		{Key: "gen_ai.response.model", Value: anyValue{StringValue: str(s.Model)}},
		{Key: "gen_ai.request.user", Value: anyValue{StringValue: str(s.KeyID + "@" + s.Project)}},
		{Key: "gen_ai.request.stream", Value: anyValue{BoolValue: b(s.Stream)}},
		{Key: "gen_ai.usage.input_tokens", Value: anyValue{IntValue: i64(s.PromptTok)}},
		{Key: "gen_ai.usage.output_tokens", Value: anyValue{IntValue: i64(s.CompTok)}},
		{Key: "gen_ai.usage.cache_read_tokens", Value: anyValue{IntValue: i64(s.CachedTok)}},
		// PRIME 扩展（gen_ai.server.* 前缀：semconv 未定义 TTFT 分解，平台补充语义；消费侧可忽略）
		{Key: "gen_ai.server.ttft_ms", Value: anyValue{DoubleValue: f64(s.TTFTMs)}},
		{Key: "gen_ai.server.prefill_ms", Value: anyValue{DoubleValue: f64(s.PrefillMs)}},
		{Key: "gen_ai.server.decode_ms", Value: anyValue{DoubleValue: f64(s.DecodeMs)}},
		{Key: "prime.route", Value: anyValue{StringValue: str(s.Route)}},          // 业务路由名（非 gen_ai 语义，保留私有）
		{Key: "prime.usage.estimated", Value: anyValue{BoolValue: b(s.Estimated)}}, // 估算口径标注
	}
	// F-I-04 会话标识进 OTLP 语义面（semconv-genai conversation.id；消费侧可按会话聚合）
	if s.SessionID != "" {
		attrs = append(attrs, Attribute{Key: "gen_ai.conversation.id", Value: anyValue{StringValue: str(s.SessionID)}})
		attrs = append(attrs, Attribute{Key: "prime.session.turn", Value: anyValue{IntValue: i64(s.Turn)}})
	}
	// F-I-01 KV/prefix 命中率进指标面（semconv-genai usage 维度；引擎侧 engine_kv_hit
	// 有值时优先——它包含引擎级前缀命中语义，cached/prompt 比值是网关侧可算下限）。
	if s.PromptTok > 0 {
		ratio := float64(s.CachedTok) / float64(s.PromptTok) * 100
		attrs = append(attrs, Attribute{Key: "gen_ai.usage.cache_read_ratio_pct", Value: anyValue{DoubleValue: f64(ratio)}})
	}
	if s.ErrCode != "" {
		attrs = append(attrs, Attribute{Key: "error.type", Value: anyValue{StringValue: str(s.ErrCode)}})
	}
	return attrs
}

// MapSpan PRIME span → OTLP span（开始/结束时间由 TS 与 TotalMs 推算）。
func MapSpan(s trace.Span) (OTLPSpan, error) {
	start, err := time.Parse(time.RFC3339, s.TS)
	if err != nil {
		return OTLPSpan{}, fmt.Errorf("span 时间解析失败 %q: %w", s.TS, err)
	}
	if len(s.TraceID) != 32 {
		return OTLPSpan{}, fmt.Errorf("trace_id 长度 %d ≠ 32 hex", len(s.TraceID))
	}
	if _, err := hex.DecodeString(s.TraceID); err != nil {
		return OTLPSpan{}, fmt.Errorf("trace_id 非 hex: %w", err)
	}
	end := start.Add(time.Duration(s.TotalMs * float64(time.Millisecond)))
	code := 0 // Unset
	name := "chat " + s.Model
	if s.Status >= 400 {
		code = 2 // Error
		name = "chat " + s.Model + " (error)"
	}
	ot := OTLPSpan{
		TraceID: s.TraceID, SpanID: spanIDFromTrace(s.TraceID), Name: name, Kind: 3,
		StartTimeUnixNano: uint64(start.UnixNano()), EndTimeUnixNano: uint64(end.UnixNano()),
		Attributes: attrsOf(s),
	}
	ot.Status.Code = code
	return ot, nil
}

// Export 批量导出（OTLP/JSON ExportTraceServiceRequest 最小形：resourceSpans 数组的单元素）。
// scope 标识导出来源与映射版本，消费侧可按 scope 过滤。
func Export(spans []trace.Span) ([]byte, ResourceSpans, error) {
	rs := ResourceSpans{}
	rs.Resource.Attributes = []Attribute{
		{Key: "service.name", Value: anyValue{StringValue: strPtr("prime-cloudgw")}},
		{Key: "prime.export.mapping", Value: anyValue{StringValue: strPtr("genai-semconv-v0.1.0")}},
	}
	out := make([]OTLPSpan, 0, len(spans))
	for i := range spans {
		ot, err := MapSpan(spans[i])
		if err != nil {
			return nil, rs, fmt.Errorf("span#%d: %w", i, err)
		}
		out = append(out, ot)
	}
	ss := struct {
		Scope struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"scope"`
		Spans []OTLPSpan `json:"spans"`
	}{}
	ss.Scope.Name = "prime.otelmap"
	ss.Scope.Version = "v1"
	ss.Spans = out
	rs.ScopeSpans = append(rs.ScopeSpans, ss)
	body, err := jsonMarshal(map[string]any{"resourceSpans": []ResourceSpans{rs}})
	if err != nil {
		return nil, rs, err
	}
	return body, rs, nil
}

func strPtr(s string) *string { return &s }

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
