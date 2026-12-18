package monitor

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
)

func newMon(t *testing.T) (*Store, *sqlDB) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	m, err := NewStore(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	return m, s
}

// sqlDB 透出底层连接（请求层聚合用）。
type sqlDB = store.Store

func pt(series string, v float64, tags map[string]string) Point {
	return Point{TS: time.Now(), Series: series, Value: v, Tags: tags}
}

// 时序入库与范围查询。
func TestIngestAndQuery(t *testing.T) {
	m, _ := newMon(t)
	base := time.Now().Add(-3 * time.Second)
	for i, v := range []float64{50, 55, 60, 65} {
		p := pt("gpu.temp/hz00-gpu/0", v, map[string]string{"node": "hz00-gpu", "gpu": "0"})
		p.TS = base.Add(time.Duration(i) * time.Second)
		if _, err := m.Ingest([]Point{p}, nil); err != nil {
			t.Fatal(err)
		}
	}
	pts, err := m.Query("gpu.temp/hz00-gpu/0", base.Add(-time.Second), base.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 4 || pts[0].Value != 50 || pts[3].Value != 65 {
		t.Errorf("范围查询不符: %+v", pts)
	}
	series, _ := m.ListSeries()
	if len(series) != 1 || series[0] != "gpu.temp/hz00-gpu/0" {
		t.Errorf("series 列表不符: %v", series)
	}
}

// 阈值告警：GPU 温度超阈值触发（PRD 验收），同 series 去重。
func TestThresholdAlert(t *testing.T) {
	m, _ := newMon(t)
	rules := []Rule{{Name: "gpu-temp-high", SeriesPfx: "gpu.temp", Op: "gt", Threshold: 85, Severity: "critical"}}
	// 正常温度
	fired, err := m.Ingest([]Point{pt("gpu.temp/hz00-gpu/0", 60, nil)}, rules)
	if err != nil {
		t.Fatal(err)
	}
	if len(fired) != 0 {
		t.Errorf("60°C 不应告警: %+v", fired)
	}
	// 超阈值
	fired, err = m.Ingest([]Point{pt("gpu.temp/hz00-gpu/0", 91, nil)}, rules)
	if err != nil {
		t.Fatal(err)
	}
	if len(fired) != 1 || fired[0].Severity != "critical" {
		t.Fatalf("91°C 应触发 critical 告警: %+v", fired)
	}
	if !strings.Contains(fired[0].Message, "gpu.temp/hz00-gpu/0") {
		t.Errorf("告警信息应含 series: %s", fired[0].Message)
	}
	// 持续高温：去重不重复触发
	fired, _ = m.Ingest([]Point{pt("gpu.temp/hz00-gpu/0", 92, nil)}, rules)
	if len(fired) != 0 {
		t.Errorf("未恢复告警应去重: %+v", fired)
	}
	active, _ := m.ActiveAlerts()
	if len(active) != 1 {
		t.Errorf("活跃告警应 1 条: %d", len(active))
	}
	// 恢复
	if err := m.ResolveAlert("gpu-temp-high", "gpu.temp/hz00-gpu/0"); err != nil {
		t.Fatal(err)
	}
	active, _ = m.ActiveAlerts()
	if len(active) != 0 {
		t.Errorf("恢复后活跃告警应 0: %d", len(active))
	}
	// 再超阈值：可再次触发
	fired, _ = m.Ingest([]Point{pt("gpu.temp/hz00-gpu/0", 93, nil)}, rules)
	if len(fired) != 1 {
		t.Errorf("恢复后再超阈值应再次告警: %+v", fired)
	}
}

// 低温（lt）规则。
func TestLowValueAlert(t *testing.T) {
	m, _ := newMon(t)
	rules := []Rule{{Name: "qps-drop", SeriesPfx: "engine.qps", Op: "lt", Threshold: 0.5, Severity: "warning"}}
	fired, _ := m.Ingest([]Point{pt("engine.qps/route", 0.1, nil)}, rules)
	if len(fired) != 1 || fired[0].Severity != "warning" {
		t.Errorf("QPS 0.1 应触发 warning: %+v", fired)
	}
}

// 三层指标齐备（基础设施/引擎/请求）。
func TestThreeLayers(t *testing.T) {
	m, st := newMon(t)
	rules := []Rule{}
	// 基础设施层：agent 推送四项
	infra := []Point{
		pt("gpu.mem/hz00-gpu/0", 24075, nil),
		pt("gpu.util/hz00-gpu/0", 87, nil),
		pt("gpu.temp/hz00-gpu/0", 65, nil),
		pt("gpu.ecc/hz00-gpu/0", 0, nil),
	}
	// 引擎层：QPS/P99/TTFT/排队/KV 命中
	engine := []Point{
		pt("engine.qps/qwen-route", 42.5, nil),
		pt("engine.p99/qwen-route", 380, nil),
		pt("engine.ttft/qwen-route", 120, nil),
		pt("engine.queue/qwen-route", 2, nil),
		pt("engine.kvhit/qwen-route", 0.35, nil),
	}
	if _, err := m.Ingest(append(infra, engine...), rules); err != nil {
		t.Fatal(err)
	}
	// 请求层：usage 聚合（时间戳用相对值，避免固定的历史 ts 被“now-1h”窗口滤掉）
	t0 := time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339)
	t1 := time.Now().UTC().Add(-29 * time.Minute).Format(time.RFC3339)
	_, err := st.DB.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, requests, error_code)
		VALUES (?,'r','qwen-8b','HIS','p',100,50,1,''),
		       (?,'r','qwen-8b','HIS','p',80,40,1,'HTTP500')`, t0, t1)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := RequestStats(st.DB, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ms := stats.ByModel["qwen-8b"]
	if ms == nil || ms.Requests != 2 || ms.Errors != 1 || ms.ErrorPct != 50 {
		t.Errorf("请求层聚合不符: %+v", ms)
	}
	if stats.ByKey["HIS"] != 2 {
		t.Errorf("按 Key 统计不符: %v", stats.ByKey)
	}
	// 面板：每个模型有 QPS 与 P99 series
	series, _ := m.ListSeries()
	has := func(pfx string) bool {
		for _, s := range series {
			if strings.HasPrefix(s, pfx) {
				return true
			}
		}
		return false
	}
	if !has("engine.qps/qwen-route") || !has("engine.p99/qwen-route") {
		t.Errorf("模型 QPS/P99 面板数据缺失: %v", series)
	}
	if !has("gpu.temp/hz00-gpu/0") || !has("gpu.mem/hz00-gpu/0") || !has("gpu.util/hz00-gpu/0") || !has("gpu.ecc/hz00-gpu/0") {
		t.Errorf("GPU 四项指标缺失: %v", series)
	}
}

// 异常检测：平稳基线后的突刺被识别；样本不足不判定。
func TestAnomalyDetection(t *testing.T) {
	m, _ := newMon(t)
	// 12 个平稳点（≈100±2）+ 1 个突刺（200）
	for i := 0; i < 12; i++ {
		p := pt("engine.p99/route", 100+float64(i%2)*2, nil)
		p.TS = time.Now().Add(time.Duration(i-12) * time.Second)
		if _, err := m.Ingest([]Point{p}, nil); err != nil {
			t.Fatal(err)
		}
	}
	a, isAnomaly, err := m.DetectAnomaly("engine.p99/route", 8, 3)
	if err != nil {
		t.Fatal(err)
	}
	if a == nil {
		t.Fatal("应返回分析结果")
	}
	// 最后一点是平稳序列的一部分 → 不是异常
	if isAnomaly {
		t.Errorf("平稳末点不应判异常: %+v", a)
	}
	// 注入突刺
	if _, err := m.Ingest([]Point{pt("engine.p99/route", 200, nil)}, nil); err != nil {
		t.Fatal(err)
	}
	a2, isAnomaly2, _ := m.DetectAnomaly("engine.p99/route", 8, 3)
	if !isAnomaly2 {
		t.Errorf("突刺应判异常: %+v", a2)
	}
	if a2.ZScore < 3 {
		t.Errorf("z-score 应 >3: %.1f", a2.ZScore)
	}
}

// 样本不足不误报。
func TestAnomalyInsufficientSamples(t *testing.T) {
	m, _ := newMon(t)
	for i := 0; i < 5; i++ {
		_, _ = m.Ingest([]Point{pt("x", float64(i), nil)}, nil)
	}
	_, isAnomaly, err := m.DetectAnomaly("x", 8, 3)
	if err != nil {
		t.Fatal(err)
	}
	if isAnomaly {
		t.Error("样本不足不应判定异常")
	}
}

// TopSeries 面板。
func TestTopSeries(t *testing.T) {
	m, _ := newMon(t)
	_, _ = m.Ingest([]Point{
		pt("gpu.util/a", 10, nil), pt("gpu.util/b", 90, nil), pt("gpu.util/c", 50, nil),
		pt("engine.qps/r", 42, nil),
	}, nil)
	top, err := m.TopSeries("gpu.util", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 2 || top[0].Series != "gpu.util/b" || top[1].Series != "gpu.util/c" {
		t.Errorf("Top 排序不符: %+v", top)
	}
}
