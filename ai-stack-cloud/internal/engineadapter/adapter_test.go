package engineadapter

// adapter_test.go：OTLP 接收/关联/聚合/装配环境变量。

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func setup(t *testing.T) (*IngestStore, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// traces 表基底（与 trace 包同构；含网关侧字段）
	if _, err := db.Exec(`CREATE TABLE request_traces (
		trace_id TEXT NOT NULL, ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
		ttft_ms REAL NOT NULL DEFAULT 0, decode_ms REAL NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	ing, err := NewIngest(db)
	if err != nil {
		t.Fatal(err)
	}
	return ing, db
}

func seedGatewaySpan(t *testing.T, db *sql.DB, traceID, route string, ttft, decode float64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO request_traces (trace_id, ts, route, model, ttft_ms, decode_ms) VALUES (?,?,?,?,?,?)`,
		traceID, "2026-12-17T01:00:00Z", route, "m1", ttft, decode)
	if err != nil {
		t.Fatal(err)
	}
}

func TestIngestAndJoin(t *testing.T) {
	ing, db := setup(t)
	seedGatewaySpan(t, db, "abc", "r1", 380, 500)

	n, err := ing.Ingest([]OTLPPoint{
		{TraceID: "abc", Engine: "vllm", TTFTMs: 300, PrefillMs: 280, DecodeMs: 480, SchedMs: 12, KVHitRatio: 0.45},
		{TraceID: "", Engine: "vllm"}, // 无 trace_id 丢弃
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("应接受 1 条，得到 %d", n)
	}
	spans, err := ing.List("", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 1 {
		t.Fatalf("应 1 条带引擎数据的 span")
	}
	e := spans[0]
	if e.TraceID != "abc" || e.EngTTFTMs != 300 || e.EngPrefill != 280 || e.EngKVHit != 0.45 {
		t.Errorf("关联数据不符: %+v", e)
	}
	if e.GwTTFTMs != 380 || e.Route != "r1" {
		t.Errorf("网关侧关联不符: %+v", e)
	}
	if !strings.HasPrefix(e.Source, "vllm") {
		t.Errorf("source=%s", e.Source)
	}
}

func TestSummary(t *testing.T) {
	ing, db := setup(t)
	// 3 个样本：TTFT 200/300/400 → p50=300 p95≈380
	for i, id := range []string{"a", "b", "c"} {
		seedGatewaySpan(t, db, id, "r1", float64(100+i*100), 500)
		ttft := float64(200 + i*100)
		if _, err := ing.Ingest([]OTLPPoint{{TraceID: id, Engine: "vllm", TTFTMs: ttft, PrefillMs: ttft * 0.8, DecodeMs: 100, SchedMs: 10, KVHitRatio: 0.5}}); err != nil {
			t.Fatal(err)
		}
	}
	sums, err := ing.Summary("")
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 1 {
		t.Fatalf("应 1 组")
	}
	a := sums[0]
	if a.Samples != 3 || a.Route != "r1" {
		t.Errorf("聚合元信息不符: %+v", a)
	}
	if a.EngTTFTP50 != 300 {
		t.Errorf("p50=%v", a.EngTTFTP50)
	}
	if a.EngTTFTP95 < 380 || a.EngTTFTP95 > 400 {
		t.Errorf("p95=%v", a.EngTTFTP95)
	}
	if a.KVHitAvg < 0.499 || a.KVHitAvg > 0.501 {
		t.Errorf("kv hit 均值=%v", a.KVHitAvg)
	}
	// 网关-引擎 TTFT 差：gw 100/200/300 均 300，eng 200/300/400 均 300 → 差 0
	if a.GwVsEngTTFTGap > 0.01 {
		t.Errorf("gap=%v（本次 gw=eng 应≈0）", a.GwVsEngTTFTGap)
	}
	// route 过滤
	sums2, _ := ing.Summary("nope")
	if len(sums2) != 0 {
		t.Errorf("过滤应空")
	}
}

func TestHandler(t *testing.T) {
	ing, db := setup(t)
	seedGatewaySpan(t, db, "xyz", "r2", 100, 100)
	h := ing.Handler()
	// 单对象
	body := `{"trace_id":"xyz","engine":"vllm","ttft_ms":90,"prefill_ms":80,"decode_ms":70,"sched_ms":5,"kv_hit":0.9}`
	r := httptest.NewRequest("POST", "/api/v1/engine/otlp", strings.NewReader(body))
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != 200 {
		t.Fatalf("单对象 %d: %s", w.Code, w.Body.String())
	}
	// 数组
	body2 := `[{"trace_id":"xyz","engine":"vllm","ttft_ms":88,"prefill_ms":77,"decode_ms":66,"sched_ms":4,"kv_hit":0.8}]`
	r2 := httptest.NewRequest("POST", "/api/v1/engine/otlp", strings.NewReader(body2))
	w2 := httptest.NewRecorder()
	h(w2, r2)
	if w2.Code != 200 {
		t.Fatalf("数组 %d", w2.Code)
	}
	var resp struct {
		Accepted int `json:"accepted"`
	}
	_ = json.Unmarshal(w2.Body.Bytes(), &resp)
	if resp.Accepted != 1 {
		t.Errorf("accepted=%d", resp.Accepted)
	}
	spans, _ := ing.List("", "", 10)
	if spans[0].EngTTFTMs != 88 {
		t.Errorf("最后一次覆盖应生效: %v", spans[0].EngTTFTMs)
	}
	// GET 拒绝
	r3 := httptest.NewRequest("GET", "/api/v1/engine/otlp", nil)
	w3 := httptest.NewRecorder()
	h(w3, r3)
	if w3.Code != 405 {
		t.Errorf("GET 应 405")
	}
}

func TestOTELJoinEnv(t *testing.T) {
	env := OTELJoinEnv("http://pime:8090/api/v1/engine/otlp", "vllm-r1", "job-1")
	for k, want := range map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://pime:8090/api/v1/engine/otlp",
		"OTEL_EXPORTER_OTLP_PROTOCOL": "http/json",
		"OTEL_SERVICE_NAME":           "vllm-r1",
		"PIME_TRACE_HEADER":           "X-PIME-Trace-ID",
	} {
		if env[k] != want {
			t.Errorf("%s=%s，期望 %s", k, env[k], want)
		}
	}
	if !strings.Contains(env["OTEL_RESOURCE_ATTRIBUTES"], "pime.job=job-1") {
		t.Errorf("resource attributes 缺 job: %v", env["OTEL_RESOURCE_ATTRIBUTES"])
	}
}

// TestParseOTLPProtobuf：手造最小 OTLP-protobuf（ResourceSpans(1)→ScopeSpans(2)→Span(2){trace_id(1),start(9),end(10)}）。
func TestParseOTLPProtobuf(t *testing.T) {
	traceID := make([]byte, 16)
	for i := range traceID {
		traceID[i] = byte(0xab)
	}
	var span []byte
	span = append(span, 0x0a, 16)
	span = append(span, traceID...)
	span = append(span, 0x49)
	var startB [8]byte
	var endB [8]byte
	start := uint64(1_000_000)
	end := uint64(6_000_000)
	for i := 0; i < 8; i++ {
		startB[i] = byte((start >> (8 * i)) & 0xff)
		endB[i] = byte((end >> (8 * i)) & 0xff)
	}
	span = append(span, startB[:]...)
	span = append(span, 0x51)
	span = append(span, endB[:]...)
	var scopeSpans []byte
	scopeSpans = append(scopeSpans, 0x12, byte(len(span)))
	scopeSpans = append(scopeSpans, span...)
	var resourceSpans []byte
	resourceSpans = append(resourceSpans, 0x12, byte(len(scopeSpans)))
	resourceSpans = append(resourceSpans, scopeSpans...)
	var top []byte
	top = append(top, 0x0a, byte(len(resourceSpans)))
	top = append(top, resourceSpans...)

	parsed, err := parseOTLPProtobuf(top)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("spans=%d", len(parsed))
	}
	p := parsed[0]
	want := strings.Repeat("ab", 16)
	if p.TraceID != want {
		t.Errorf("trace_id=%s 期望 %s", p.TraceID, want)
	}
	if p.TTFTMs != 5.0 {
		t.Errorf("TTFT=%v 期望 5.0", p.TTFTMs)
	}
}
