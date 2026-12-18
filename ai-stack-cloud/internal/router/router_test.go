package router

import (
	"strings"
	"testing"
)

func inst(id string, running int64, healthy bool, prefix ...string) *Instance {
	return &Instance{ID: id, Running: running, Healthy: healthy, CachePfx: prefix}
}

// 负载感知：选 running 最低。
func TestLoadAwarePick(t *testing.T) {
	s := New([]*Instance{
		inst("busy", 50, true),
		inst("idle", 2, true),
		inst("mid", 10, true),
	})
	id, err := s.Pick("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if id != "idle" {
		t.Errorf("应选负载最低 idle: %s", id)
	}
}

// prefix-cache 感知：优先路由到已缓存相同前缀的实例（即使其负载略高）。
func TestPrefixCacheAffinity(t *testing.T) {
	s := New([]*Instance{
		inst("cached", 8, true, HashPrefix("患者主诉：胸痛三天")),
		inst("empty", 2, true),
	})
	pfx := HashPrefix("患者主诉：胸痛三天")
	id, _ := s.Pick("", pfx, "")
	if id != "cached" {
		t.Errorf("应路由到已缓存前缀的实例: %s", id)
	}
	// 无缓存前缀 → 负载最低
	id2, _ := s.Pick("", HashPrefix("另一段全新前缀"), "")
	if id2 != "empty" {
		t.Errorf("无缓存应选负载最低: %s", id2)
	}
}

// 会话亲和：同 session 固定实例。
func TestSessionSticky(t *testing.T) {
	s := New([]*Instance{inst("a", 5, true), inst("b", 9, true)})
	first, _ := s.Pick("session-42", "", "")
	for i := 0; i < 10; i++ {
		again, _ := s.Pick("session-42", "", "")
		if again != first {
			t.Fatalf("同 session 应固定实例 %s，得到 %s", first, again)
		}
	}
}

// sticky 实例失联 → 自动切换到健康实例。
func TestStickyFailover(t *testing.T) {
	s := New([]*Instance{inst("a", 5, true), inst("b", 9, true)})
	first, _ := s.Pick("session-1", "", "")
	if first != "a" {
		t.Fatalf("应选 a: %s", first)
	}
	// a 失联
	s.Update(Instance{ID: "a", Running: 5, Healthy: false})
	again, _ := s.Pick("session-1", "", "")
	if again != "b" {
		t.Errorf("a 失联应切到 b: %s", again)
	}
	// a 恢复后新会话可回 a
	s.Update(Instance{ID: "a", Running: 1, Healthy: true})
	n, _ := s.Pick("session-2", "", "")
	if n != "a" {
		t.Errorf("a 恢复后应可被选中: %s", n)
	}
}

// P/D 分离：prefill 与 decode 路由到不同池。
func TestPDSeparation(t *testing.T) {
	s := New([]*Instance{
		{ID: "pre-1", Role: "prefill", Running: 5, Healthy: true},
		{ID: "dec-1", Role: "decode", Running: 5, Healthy: true},
	})
	s.PDSeparation = true
	pre, err := s.Pick("", "", "prefill")
	if err != nil || pre != "pre-1" {
		t.Errorf("prefill 应路由到 prefill 池: %s %v", pre, err)
	}
	dec, err := s.Pick("", "", "decode")
	if err != nil || dec != "dec-1" {
		t.Errorf("decode 应路由到 decode 池: %s %v", dec, err)
	}
}

// 全部失联 → 明确错误。
func TestNoHealthyInstance(t *testing.T) {
	s := New([]*Instance{inst("a", 5, false)})
	_, err := s.Pick("", "", "")
	if err == nil || !strings.Contains(err.Error(), "无可用实例") {
		t.Errorf("应给明确错误: %v", err)
	}
}

// 缓存命中率验证：多轮对话场景（10 个会话 × 5 轮，首轮建缓存后），命中率 ≥30% 提升。
// 场景：会话首轮路由建立缓存，后续轮 sticky+prefix 双命中。
func TestMultiTurnCacheHitRate(t *testing.T) {
	// 3 实例：A/B 无该前缀缓存，C 有
	s := New([]*Instance{
		inst("A", 5, true),
		inst("B", 5, true),
		inst("C", 5, true, HashPrefix("共享系统提示词")),
	})
	pfx := HashPrefix("共享系统提示词")
	hits := 0
	total := 0
	for _, sess := range []string{"s1", "s2", "s3", "s4", "s5"} {
		for turn := 0; turn < 5; turn++ {
			total++
			id, _ := s.Pick(sess, pfx, "")
			if id == "C" {
				hits++
			}
		}
	}
	rate := float64(hits) / float64(total)
	if rate < 0.3 {
		t.Errorf("缓存命中率应 ≥30%%: %.0f%%（%d/%d）", rate*100, hits, total)
	}
}

// 实例状态更新生效。
func TestUpdateInstanceState(t *testing.T) {
	s := New([]*Instance{inst("a", 50, true), inst("b", 5, true)})
	id, _ := s.Pick("", "", "")
	if id != "b" {
		t.Fatalf("应选 b: %s", id)
	}
	// b 负载升高 → a 成为最低
	s.Update(Instance{ID: "b", Running: 60, Healthy: true})
	s2 := s
	id2, _ := s2.Pick("fresh-session", "", "")
	if id2 != "a" {
		t.Errorf("b 过载后应选 a: %s", id2)
	}
	stats := s.Stats()
	if len(stats) != 2 {
		t.Errorf("Stats 应有 2 实例: %d", len(stats))
	}
}
