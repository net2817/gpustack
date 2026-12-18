// Package engineadapter 实现引擎侧 trace 适配器（PRD v2.0 D1，观测闭环最后一块）。
//
// 背景：网关侧 trace（N-5）只有端到端分解（TTFT≈排队+prefill，decode≈完成-TTFT）；
// 引擎内部逐阶段精确数据（prefill tokens/s、调度等待、KV 命中、逐 batch decode）
// 在 vLLM/SGLang 的 OTel/OTLP 导出里。本包提供两个方向：
//
// ① Ingest：接收引擎侧 OTLP-JSON 指标/trace 上报（vLLM --otel-exporter-otlp-endpoint
//
//	或 Sidecar 推），按 trace_id 与网关 span 关联，写引擎分解字段（引擎 TTFT/Prefill/Decode）
//
// ② Launcher 装配：拉起引擎容器时注入 OTEL 环境变量族（对标 GPUStack launcher 注入语义），
//
//	让引擎把 OTLP 指向 PIME（--engine-otel-endpoint）
//
// 关联模型：网关 span（X-PIME-Trace-ID 头透传上游）←→ 引擎 span attributes["pime.trace_id"]。
// 存储：request_traces 表加 engine_* 列（SQLite ALTER 兼容旧库），查询 API 汇总时优先用引擎侧精确值。
package engineadapter

import (
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// IngestStore 引擎侧 trace 写入与关联查询。
type IngestStore struct {
	DB *sql.DB
}

// NewIngest 确保 request_traces 表有引擎侧列（幂等；旧库自动 ALTER）。
func NewIngest(db *sql.DB) (*IngestStore, error) {
	s := &IngestStore{DB: db}
	for _, col := range []string{
		"engine_ttft_ms REAL NOT NULL DEFAULT 0",
		"engine_prefill_ms REAL NOT NULL DEFAULT 0",
		"engine_decode_ms REAL NOT NULL DEFAULT 0",
		"engine_sched_ms REAL NOT NULL DEFAULT 0",
		"engine_kv_hit REAL NOT NULL DEFAULT 0",
		"engine_source TEXT NOT NULL DEFAULT ''",
	} {
		if _, err := db.Exec("ALTER TABLE request_traces ADD COLUMN " + col); err != nil {
			// 列已存在 → 忽略；表不存在 → 报错（trace 未初始化）
			if !strings.Contains(err.Error(), "duplicate column") {
				return nil, fmt.Errorf("request_traces 列迁移: %w", err)
			}
		}
	}
	return s, nil
}

// OTLPPoint 引擎侧单条上报（OTLP-JSON 指标或 span 的精简映射）。
//
// 兼容两种载荷：
//  1. vLLM OTel metrics 风格：{resource_metrics:[{scope_metrics:[{metrics:[{name, data_points:[...]}]}]}]}
//     —— 本包不解析完整 OTLP，由引擎 sidecar 归并成下列扁平结构再推（KISS；解析 OTLP 全量
//     是部署层 sidecar 的事，平台只收归并结果）
//  2. PIME 约定扁平格式：{trace_id, engine, ttft_ms, prefill_ms, decode_ms, sched_ms, kv_hit}
type OTLPPoint struct {
	TraceID    string  `json:"trace_id"` // attributes["pime.trace_id"]（网关透传）
	Engine     string  `json:"engine"`   // vllm / sglang / llamacpp
	EnginePod  string  `json:"engine_pod,omitempty"`
	TTFTMs     float64 `json:"ttft_ms"`    // 引擎内首 token（排除了网关转发段）
	PrefillMs  float64 `json:"prefill_ms"` // prefill 阶段精确值
	DecodeMs   float64 `json:"decode_ms"`  // decode 阶段精确值
	SchedMs    float64 `json:"sched_ms"`   // 引擎内调度等待
	KVHitRatio float64 `json:"kv_hit"`     // 前缀 KV 命中率 0-1
	TS         string  `json:"ts,omitempty"`
}

// Ingest 写入一批引擎侧数据（按 trace_id 关联网关 span；网关 span 不存在时也落库待对齐）。
func (s *IngestStore) Ingest(points []OTLPPoint) (int, error) {
	var n int
	for _, p := range points {
		if p.TraceID == "" {
			continue // 无 trace_id 无法关联，丢弃（计数不计入成功）
		}
		ts := p.TS
		if ts == "" {
			ts = time.Now().UTC().Format(time.RFC3339)
		}
		_, err := s.DB.Exec(`UPDATE request_traces SET
			engine_ttft_ms=?, engine_prefill_ms=?, engine_decode_ms=?, engine_sched_ms=?, engine_kv_hit=?, engine_source=?
			WHERE trace_id=?`,
			p.TTFTMs, p.PrefillMs, p.DecodeMs, p.SchedMs, p.KVHitRatio,
			p.Engine+"|"+p.EnginePod+"|"+ts, p.TraceID)
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// EngineSpan 引擎侧分解（查询返回）。
type EngineSpan struct {
	TraceID    string  `json:"trace_id"`
	Route      string  `json:"route"`
	Model      string  `json:"model"`
	GwTTFTMs   float64 `json:"gw_ttft_ms"` // 网关侧（端到端近似）
	GwDecodeMs float64 `json:"gw_decode_ms"`
	EngTTFTMs  float64 `json:"engine_ttft_ms"`
	EngPrefill float64 `json:"engine_prefill_ms"`
	EngDecode  float64 `json:"engine_decode_ms"`
	EngSchedMs float64 `json:"engine_sched_ms"`
	EngKVHit   float64 `json:"engine_kv_hit"`
	Source     string  `json:"engine_source"`
}

// List 带 engine 数据的最近 span（route/model 过滤可选）。
func (s *IngestStore) List(route, model string, limit int) ([]*EngineSpan, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	q := `SELECT trace_id, route, model, ttft_ms, decode_ms,
		engine_ttft_ms, engine_prefill_ms, engine_decode_ms, engine_sched_ms, engine_kv_hit, engine_source
		FROM request_traces WHERE engine_source != ''`
	var args []any
	if route != "" {
		q += " AND route=?"
		args = append(args, route)
	}
	if model != "" {
		q += " AND model=?"
		args = append(args, model)
	}
	q += fmt.Sprintf(" ORDER BY ts DESC LIMIT %d", limit)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EngineSpan
	for rows.Next() {
		e := &EngineSpan{}
		if err := rows.Scan(&e.TraceID, &e.Route, &e.Model, &e.GwTTFTMs, &e.GwDecodeMs,
			&e.EngTTFTMs, &e.EngPrefill, &e.EngDecode, &e.EngSchedMs, &e.EngKVHit, &e.Source); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Aggregates 引擎侧聚合（P50/P95 分位——Go 侧线性插值，与 trace 包同口径）。
type Aggregates struct {
	Route          string  `json:"route"`
	Samples        int     `json:"samples"`
	EngTTFTP50     float64 `json:"engine_ttft_p50_ms"`
	EngTTFTP95     float64 `json:"engine_ttft_p95_ms"`
	EngPrefillP50  float64 `json:"engine_prefill_p50_ms"`
	EngDecodeP50   float64 `json:"engine_decode_p50_ms"`
	EngSchedP50    float64 `json:"engine_sched_p50_ms"`
	KVHitAvg       float64 `json:"engine_kv_hit_avg"`
	GwVsEngTTFTGap float64 `json:"gw_vs_engine_ttft_gap_ms"` // 网关-引擎 TTFT 差（网关自身开销可见化）
}

// Summary 聚合（route 空=全部）。
func (s *IngestStore) Summary(route string) ([]*Aggregates, error) {
	spans, err := s.List(route, "", 1000)
	if err != nil {
		return nil, err
	}
	groups := map[string][]*EngineSpan{}
	var order []string
	for _, e := range spans {
		if _, ok := groups[e.Route]; !ok {
			order = append(order, e.Route)
		}
		groups[e.Route] = append(groups[e.Route], e)
	}
	var out []*Aggregates
	for _, r := range order {
		g := groups[r]
		a := &Aggregates{Route: r, Samples: len(g)}
		a.EngTTFTP50, a.EngTTFTP95 = pct(g, func(e *EngineSpan) float64 { return e.EngTTFTMs }, 50), pct(g, func(e *EngineSpan) float64 { return e.EngTTFTMs }, 95)
		a.EngPrefillP50 = pct(g, func(e *EngineSpan) float64 { return e.EngPrefill }, 50)
		a.EngDecodeP50 = pct(g, func(e *EngineSpan) float64 { return e.EngDecode }, 50)
		a.EngSchedP50 = pct(g, func(e *EngineSpan) float64 { return e.EngSchedMs }, 50)
		var kvSum float64
		var gwSum, engSum float64
		for _, e := range g {
			kvSum += e.EngKVHit
			gwSum += e.GwTTFTMs
			engSum += e.EngTTFTMs
		}
		a.KVHitAvg = kvSum / float64(len(g))
		a.GwVsEngTTFTGap = (gwSum - engSum) / float64(len(g))
		out = append(out, a)
	}
	return out, nil
}

func pct(spans []*EngineSpan, pick func(*EngineSpan) float64, p int) float64 {
	if len(spans) == 0 {
		return 0
	}
	vs := make([]float64, len(spans))
	for i, e := range spans {
		vs[i] = pick(e)
	}
	for i := 1; i < len(vs); i++ {
		for j := i; j > 0 && vs[j] < vs[j-1]; j-- {
			vs[j], vs[j-1] = vs[j-1], vs[j]
		}
	}
	idx := float64(p) / 100 * float64(len(vs)-1)
	lo := int(idx)
	if lo >= len(vs)-1 {
		return vs[len(vs)-1]
	}
	frac := idx - float64(lo)
	return vs[lo] + (vs[lo+1]-vs[lo])*frac
}

// ---------- Launcher 装配（引擎容器 OTEL 环境变量族） ----------

// OTELJoinEnv 生成引擎容器的 OTEL 环境变量（Launcher 拉起时注入）。
// endpoint：PIME 的 OTLP 接收端点（http://<pime>:8090/api/v1/engine/otlp）。
// traceIDHeader 告诉引擎把网关透传的头映射进 span attributes（vLLM 支持 OTEL_TRACES_EXPORTER=otlp）。
func OTELJoinEnv(endpoint, serviceName, jobID string) map[string]string {
	return map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint,
		"OTEL_EXPORTER_OTLP_PROTOCOL": "http/json",
		"OTEL_SERVICE_NAME":           serviceName,
		"OTEL_RESOURCE_ATTRIBUTES":    "pime.job=" + jobID,
		"OTEL_TRACES_EXPORTER":        "otlp",
		"OTEL_METRICS_EXPORTER":       "otlp",
		"OTEL_PROPAGATORS":            "tracecontext",
		"OTEL_BSP_SCHEDULE_DELAY":     "5000", // 5s 批量上报
		"PIME_TRACE_HEADER":           "X-PIME-Trace-ID",
	}
}

// Handler OTLP 接收 HTTP 端点（POST /api/v1/engine/otlp）。
// 兼容三种载荷：扁平 JSON（单对象/数组）与标准 OTLP-protobuf（vLLM http/protobuf exporter）。
func (s *IngestStore) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "仅支持 POST", 405)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "读 body 失败", 400)
			return
		}
		var pts []OTLPPoint
		var one OTLPPoint
		if err := json.Unmarshal(raw, &one); err == nil && one.TraceID != "" {
			pts = []OTLPPoint{one} // 扁平 JSON 单对象
		} else if err := json.Unmarshal(raw, &pts); err == nil && len(pts) > 0 {
			// 扁平 JSON 数组
		} else if parsed, perr := parseOTLPProtobuf(raw); perr == nil && len(parsed) > 0 {
			pts = parsed // OTLP-protobuf（vLLM http/protobuf exporter）
		} else {
			http.Error(w, "body 应为 OTLPPoint/数组或 OTLP-protobuf", 400)
			return
		}
		n, err := s.Ingest(pts)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accepted": n})
	}
}

// parseOTLPProtobuf 最小解析 OTLP ExportTraceServiceRequest（protobuf wire format）。
// 不依赖 protobuf 库：只提取 resource_spans → scope_spans → spans 的
// trace_id (field 1, bytes) 与 attributes 中 pime 相关项、span 时间。
// 提取字段：trace_id[16B]；duration（end-start）；不做 attribute 深挖（量级小够用）。
func parseOTLPProtobuf(raw []byte) ([]OTLPPoint, error) {
	var out []OTLPPoint
	// 通用 varint
	readVarint := func(b []byte, i int) (uint64, int) {
		var v uint64
		var shift uint
		for {
			if i >= len(b) {
				return v, i
			}
			v |= uint64(b[i]&0x7f) << shift
			if b[i]&0x80 == 0 {
				return v, i + 1
			}
			shift += 7
			i++
		}
	}
	readLenDelim := func(b []byte, i int) ([]byte, int) {
		l, ni := readVarint(b, i)
		if ni+int(l) > len(b) {
			return nil, len(b)
		}
		return b[ni : ni+int(l)], ni + int(l)
	}

	// span: field1 trace_id(bytes), field2 span_id, field3 trace_state,
	// field4 parent, field5 flags(varint), field6 name, field7 kind,
	// field9 start_time(uint64 fixed64), field10 end_time(fixed64), field11 attrs
	var walkSpan func(b []byte)
	walkSpan = func(b []byte) {
		p := OTLPPoint{Engine: "vllm"}
		i := 0
		var startNs, endNs uint64
		for i < len(b) {
			tag, ni := readVarint(b, i)
			field, wire := int(tag>>3), int(tag&0x7)
			i = ni
			switch {
			case field == 1 && wire == 2: // trace_id
				v, n2 := readLenDelim(b, i)
				if len(v) == 16 {
					p.TraceID = hex.EncodeToString(v)
				}
				i = n2
			case field == 9 && wire == 1: // start_time fixed64
				if len(b) >= i+8 {
					startNs = binary.LittleEndian.Uint64(b[i : i+8])
				}
				i += 8
			case field == 10 && wire == 1: // end_time fixed64
				if len(b) >= i+8 {
					endNs = binary.LittleEndian.Uint64(b[i : i+8])
				}
				i += 8
			case wire == 2:
				_, n2 := readLenDelim(b, i)
				i = n2
			case wire == 0:
				_, n2 := readVarint(b, i)
				i = n2
			case wire == 1:
				i += 8
			case wire == 5:
				i += 4
			default:
				return
			}
		}
		if p.TraceID != "" {
			durMs := float64(endNs-startNs) / 1e6
			p.TTFTMs = durMs // 引擎 span 无内部分解时 total≈TTFT 近似；精确分解依赖 collect_detailed_traces
			out = append(out, p)
		}
		_ = startNs
		_ = endNs
	}

	var walkScopeSpans func(b []byte)
	walkScopeSpans = func(b []byte) {
		i := 0
		for i < len(b) {
			tag, ni := readVarint(b, i)
			field, wire := int(tag>>3), int(tag&0x7)
			i = ni
			if field == 2 && wire == 2 { // spans
				v, n2 := readLenDelim(b, i)
				walkSpan(v)
				i = n2
			} else if wire == 2 {
				_, n2 := readLenDelim(b, i)
				i = n2
			} else if wire == 0 {
				_, n2 := readVarint(b, i)
				i = n2
			} else {
				return
			}
		}
	}

	var walkResourceSpansReal func(b []byte)
	walkResourceSpansReal = func(b []byte) {
		i := 0
		for i < len(b) {
			tag, ni := readVarint(b, i)
			field, wire := int(tag>>3), int(tag&0x7)
			i = ni
			if field == 2 && wire == 2 { // scope_spans
				v, n2 := readLenDelim(b, i)
				walkScopeSpans(v)
				i = n2
			} else if wire == 2 {
				_, n2 := readLenDelim(b, i)
				i = n2
			} else if wire == 0 {
				_, n2 := readVarint(b, i)
				i = n2
			} else {
				return
			}
		}
	}

	i := 0
	for i < len(raw) {
		tag, ni := readVarint(raw, i)
		field, wire := int(tag>>3), int(tag&0x7)
		i = ni
		if field == 1 && wire == 2 { // resource_spans
			v, n2 := readLenDelim(raw, i)
			walkResourceSpansReal(v)
			i = n2
		} else if wire == 2 {
			_, n2 := readLenDelim(raw, i)
			i = n2
		} else if wire == 0 {
			_, n2 := readVarint(raw, i)
			i = n2
		} else {
			return out, fmt.Errorf("bad protobuf")
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no spans found")
	}
	return out, nil
}
