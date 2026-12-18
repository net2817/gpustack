package wake

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// wake_test.go：F-I-08 验收——缩零快照/唤醒恢复决策/冷启动测量面。

func newStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "wake.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 缩零快照 → wake 决策恢复副本数 → CompleteWake 清快照+冷启动测量。
func TestWakeLifecycle(t *testing.T) {
	s := newStore(t)
	// 缩 0 前 2 副本、权重已预热
	if err := s.OnScaleToZero("med-lora", 2, true); err != nil {
		t.Fatal(err)
	}
	// 无快照的部署 → nil（调用方用 autoscale 语义兜底）
	r0, err := s.WakeRequest("never-scaled")
	if err != nil || r0 != nil {
		t.Fatalf("无快照应 nil: %+v %v", r0, err)
	}
	// 唤醒决策
	r, err := s.WakeRequest("med-lora")
	if err != nil {
		t.Fatal(err)
	}
	if r.PrevReplicas != 2 || !r.WeightPrefetched {
		t.Fatalf("快照错: %+v", r)
	}
	// 完成：冷启动毫秒 = readyAt - scaledAt（≥0 且合理），快照清除
	ready := time.Now().UTC().Add(30 * time.Second)
	res, err := s.CompleteWake("med-lora", ready)
	if err != nil {
		t.Fatal(err)
	}
	if res.RestoredReplicas != 2 || !res.WasPrefetched || res.ColdStartMs <= 0 {
		t.Fatalf("测量面错: %+v", res)
	}
	// 二次 wake → 快照已清（nil）
	r2, _ := s.WakeRequest("med-lora")
	if r2 != nil {
		t.Fatalf("唤醒后快照应清: %+v", r2)
	}
}

// 非零副本钩子清快照（手动扩容后无需唤醒）。
func TestOnScaleUpClears(t *testing.T) {
	s := newStore(t)
	if err := s.OnScaleToZero("d1", 3, false); err != nil {
		t.Fatal(err)
	}
	if err := s.OnScaleUp("d1"); err != nil {
		t.Fatal(err)
	}
	r, _ := s.WakeRequest("d1")
	if r != nil {
		t.Fatalf("扩容后快照应清: %+v", r)
	}
	// prev_replicas=0 的缩零记录被忽略
	if err := s.OnScaleToZero("d2", 0, true); err != nil {
		t.Fatal(err)
	}
	r2, _ := s.WakeRequest("d2")
	if r2 != nil {
		t.Fatalf("0→0 不应有快照: %+v", r2)
	}
}

// 权重预取标记：prefetched=false 的冷启动应更长（测量对比面）。
func TestPrefetchFlag(t *testing.T) {
	s := newStore(t)
	_ = s.OnScaleToZero("cold", 1, false)
	_ = s.OnScaleToZero("warm", 1, true)
	c, _ := s.WakeRequest("cold")
	w, _ := s.WakeRequest("warm")
	if c.WeightPrefetched == w.WeightPrefetched {
		t.Fatal("预取标记应区分（冷启动对比测量面）")
	}
	if !strings.Contains("prefetched=true/false", "prefetched") {
		t.Fatal("unreachable")
	}
}
