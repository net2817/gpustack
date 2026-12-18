package trace

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func newStore(t *testing.T, sample float64) (*Store, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db, sample)
	if err != nil {
		t.Fatal(err)
	}
	return s, db
}

func span(route string, ttft, decode float64, stream bool) Span {
	return Span{
		TraceID: NewTraceID(), TS: time.Now().UTC().Format(time.RFC3339),
		Route: route, Model: "m-upstream", KeyID: "k1", Project: "p",
		Status: 200, Stream: stream,
		TTFTMs: ttft, PrefillMs: ttft, DecodeMs: decode, TotalMs: ttft + decode,
		PromptTok: 100, CompTok: 50,
	}
}

func TestRecordAndGet(t *testing.T) {
	s, _ := newStore(t, 1.0)
	sp := span("qwen-route", 120, 380, true)
	s.Record(sp)
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(sp.TraceID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Route != "qwen-route" || got.TTFTMs != 120 || got.DecodeMs != 380 || !got.Stream {
		t.Errorf("回读不符: %+v", got)
	}
	if got.TraceID != sp.TraceID {
		t.Errorf("trace_id 不符: %s", got.TraceID)
	}
	if _, err := s.Get("nonexistent"); err == nil {
		t.Error("不存在的 trace 应报错")
	}
}

func TestList_FilterRoute(t *testing.T) {
	s, _ := newStore(t, 1.0)
	s.Record(span("route-a", 10, 20, false))
	s.Record(span("route-b", 30, 40, false))
	s.Record(span("route-a", 50, 60, false))
	_ = s.Flush()
	got, err := s.List("route-a", "", time.Now().Add(-time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("route-a 应 2 条，得到 %d", len(got))
	}
	all, _ := s.List("", "", time.Now().Add(-time.Hour), 100)
	if len(all) != 3 {
		t.Fatalf("全路由应 3 条，得到 %d", len(all))
	}
}

func TestSummary_TTFTDecomposition(t *testing.T) {
	s, _ := newStore(t, 1.0)
	// route-a：5 个流式请求，prefill 100ms、decode 300ms（占比 25%）
	for i := 0; i < 5; i++ {
		s.Record(span("route-a", 100+float64(i), 300, true))
	}
	// route-a：1 个非流式（decode=0）
	s.Record(span("route-a", 200, 0, false))
	_ = s.Flush()
	sum, err := s.Summary("route-a", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Samples != 6 {
		t.Fatalf("样本数应 6，得到 %d", sum.Samples)
	}
	if sum.TTFTP50Ms != 103 { // 排序后 [100,101,102,103,104,200]，pct(0.5*6=3) → 103
		t.Errorf("TTFT p50 错误: %v", sum.TTFTP50Ms)
	}
	if sum.TTFTP99Ms != 200 {
		t.Errorf("TTFT p99 错误: %v", sum.TTFTP99Ms)
	}
	// prefill 占比 = 504/(504+1500)=25.15% 附近（非流式 decode=0 计入 prefill 侧）
	if sum.PrefillShare < 0.30 || sum.PrefillShare > 0.34 {
		t.Errorf("prefill 占比异常: %v", sum.PrefillShare)
	}
	if sum.StreamRatio != float64(5)/float64(6) {
		t.Errorf("流式占比错误: %v", sum.StreamRatio)
	}
}

func TestSummary_Empty(t *testing.T) {
	s, _ := newStore(t, 1.0)
	sum, err := s.Summary("none", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Samples != 0 {
		t.Errorf("空库样本应 0: %+v", sum)
	}
}

func TestSampling(t *testing.T) {
	full, _ := newStore(t, 1.0)
	for i := 0; i < 100; i++ {
		if !full.Sampled() {
			t.Fatal("采样率 1.0 应全过")
		}
	}
	none, _ := newStore(t, 0.001)
	pass := 0
	for i := 0; i < 2000; i++ {
		if none.Sampled() {
			pass++
		}
	}
	if pass > 50 { // 0.1% 期望 2；>50 = 采样率失效
		t.Errorf("低采样率放行过多: %d/2000", pass)
	}
}

func TestRetention(t *testing.T) {
	s, _ := newStore(t, 1.0)
	old := span("r", 10, 10, false)
	old.TS = time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	s.Record(old)
	s.Record(span("r", 10, 10, false))
	_ = s.Flush()
	n, err := s.Retention(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("应清理 1 条旧行，得到 %d", n)
	}
	got, _ := s.List("", "", time.Now().Add(-72*time.Hour), 100)
	if len(got) != 1 {
		t.Errorf("保留期内应剩 1 条: %d", len(got))
	}
}

func TestTraceID_Unique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 10000; i++ {
		id := NewTraceID()
		if seen[id] {
			t.Fatalf("trace_id 重复: %s", id)
		}
		seen[id] = true
	}
}
