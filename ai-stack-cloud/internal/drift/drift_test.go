package drift

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// drift_test.go：F-OB-04 验收——注入质量劣化样本后 ≤1 检测周期告警。

func newDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "drift.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE request_traces (
		trace_id TEXT NOT NULL, ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
		key_id TEXT NOT NULL DEFAULT '', project TEXT NOT NULL DEFAULT '', status INTEGER NOT NULL,
		stream INTEGER NOT NULL DEFAULT 0, ttft_ms REAL NOT NULL DEFAULT 0, prefill_ms REAL NOT NULL DEFAULT 0,
		decode_ms REAL NOT NULL DEFAULT 0, total_ms REAL NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0, completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0, estimated INTEGER NOT NULL DEFAULT 0,
		err_code TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', turn INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	return db
}

// insSpan 写 n 条 span（errN 条错误；totalMs/prompt/comp 每条同值）。
func insSpan(t *testing.T, db *sql.DB, ts time.Time, model string, n, errN, totalMs, prompt, comp int) {
	t.Helper()
	for i := 0; i < n; i++ {
		ec := ""
		if i < errN {
			ec = "HTTP500"
		}
		if _, err := db.Exec(`INSERT INTO request_traces
			(trace_id,ts,route,model,status,total_ms,prompt_tokens,completion_tokens,err_code)
			VALUES (?,?,?,?,200,?,?,?,?)`,
			fmt.Sprintf("t-%s-%d", ts.Format("150405"), i),
			ts.UTC().Format(time.RFC3339), "r1", model, float64(totalMs), prompt, comp, ec); err != nil {
			t.Fatal(err)
		}
	}
}

func hourBase() time.Time { return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC) }

// 错误率漂移：基线 5 桶×10% 错误，最后桶 60% → error_drift。
func TestErrorDrift(t *testing.T) {
	db := newDB(t)
	now := hourBase()
	for h := 6; h >= 1; h-- {
		insSpan(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour).Add(10*time.Minute), "m1", 20, 2, 500, 100, 50)
	}
	insSpan(t, db, now.Truncate(time.Hour).Add(10*time.Minute), "m1", 20, 12, 500, 100, 50)
	c := New(db)
	c.NowFn = func() time.Time { return now }
	bs, _ := c.buckets(c.NowFn().Add(-13 * time.Hour))
	for _, b := range bs {
		t.Logf("bucket %s n=%d errs=%d avgMs=%.0f", b.hour, b.n, b.errs, b.avgMs)
	}
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("findings: %+v", findings)
	found := false
	for _, f := range findings {
		if f.Model == "m1" && f.Kind == "error_drift" {
			found = true
		}
	}
	if !found {
		t.Fatalf("应发现 error_drift: %+v", findings)
	}
}

// 延迟漂移：基线 500ms，最后桶 2000ms（×4，且 >1.2×基线）→ latency_drift。
func TestLatencyDrift(t *testing.T) {
	db := newDB(t)
	now := hourBase()
	for h := 6; h >= 1; h-- {
		insSpan(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour).Add(10*time.Minute), "m1", 20, 0, 500, 100, 50)
	}
	insSpan(t, db, now.Truncate(time.Hour).Add(10*time.Minute), "m1", 20, 0, 2000, 100, 50)
	c := New(db)
	c.NowFn = func() time.Time { return now }
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range findings {
		if f.Model == "m1" && f.Kind == "latency_drift" {
			found = true
		}
	}
	if !found {
		t.Fatalf("应发现 latency_drift: %+v", findings)
	}
}

// 输出坍缩：基线 completion/prompt=0.5，最后桶 0.01（<0.05 且 <0.5×基线）→ output_collapse。
func TestOutputCollapse(t *testing.T) {
	db := newDB(t)
	now := hourBase()
	for h := 6; h >= 1; h-- {
		insSpan(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour).Add(10*time.Minute), "m1", 20, 0, 500, 100, 50)
	}
	insSpan(t, db, now.Truncate(time.Hour).Add(10*time.Minute), "m1", 20, 0, 500, 100, 1)
	c := New(db)
	c.NowFn = func() time.Time { return now }
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range findings {
		if f.Model == "m1" && f.Kind == "output_collapse" {
			found = true
		}
	}
	if !found {
		t.Fatalf("应发现 output_collapse: %+v", findings)
	}
}

// 正常波动不误报。
func TestNoFalsePositive(t *testing.T) {
	db := newDB(t)
	now := hourBase()
	for h := 7; h >= 1; h-- {
		ms := 500 + h*10 // 510-570 缓慢波动
		errN := 2
		if h%2 == 0 {
			errN = 3
		}
		insSpan(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour).Add(10*time.Minute), "m1", 20, errN, ms, 100, 50)
	}
	c := New(db)
	c.NowFn = func() time.Time { return now }
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("正常波动不应告警: %+v", findings)
	}
}

// 低流量桶（<MinSamplesPerBucket）不进序列——深夜桶不制造误报基线。
func TestLowTrafficSkipped(t *testing.T) {
	db := newDB(t)
	now := hourBase()
	for h := 6; h >= 1; h-- {
		insSpan(t, db, now.Add(-time.Duration(h)*time.Hour).Truncate(time.Hour).Add(10*time.Minute), "m1", 20, 0, 500, 100, 50)
	}
	// 最后桶只有 3 条（低于 minN=10）→ 被跳过 → 序列只剩基线 → <minBase+1 不判
	insSpan(t, db, now.Truncate(time.Hour).Add(10*time.Minute), "m1", 3, 3, 5000, 100, 50)
	c := New(db)
	c.NowFn = func() time.Time { return now }
	findings, err := c.Check()
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("低流量末桶应被跳过: %+v", findings)
	}
}

// 采样回流：rate=0.25（denom=4）→ 20 条抽 5 条；脱敏模式不含 route。
func TestSampleAndRecord(t *testing.T) {
	db := newDB(t)
	now := hourBase()
	for i := 0; i < 20; i++ {
		insSpan(t, db, now.Add(-time.Duration(i)*time.Minute), "m1", 1, 0, 500, 100, 50)
	}
	jsonl, n, err := SampleAndRecord(db, "m1", 0.25, 100, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("rate=0.25 应采 5 条: %d", n)
	}
	if !strings.Contains(jsonl, "prompt_tokens=100") {
		t.Fatalf("回流行应含 token 信息: %s", jsonl)
	}
	masked, _, err := SampleAndRecord(db, "m1", 1.0, 10, now, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(masked, "route=") {
		t.Fatalf("脱敏模式不应含 route: %s", masked)
	}
	if !strings.Contains(masked, "[脱敏样本") {
		t.Fatalf("脱敏行应带标记: %s", masked)
	}
}
