package router

import (
	"errors"
	"strings"
	"testing"
)

// policy_test.go：F-I-02 验收——策略注册接口 + 启用开关语义 + 放弃回退。

// kvAwarePolicy KV/前缀感知准入（示例策略）：KV 空闲率最高的实例优先。
type kvAwarePolicy struct{}

func (kvAwarePolicy) Name() string { return "kv-aware" }

func (kvAwarePolicy) Pick(sessionID, promptPrefix, wantRole string, cands []*Instance) (string, error) {
	if len(cands) == 0 {
		return "", ErrNoPolicyDecision
	}
	best := cands[0]
	for _, c := range cands[1:] {
		if (1 - c.KVUsed) > (1 - best.KVUsed) {
			best = c
		}
	}
	return best.ID, nil
}

// noopPolicy 永不决策（验证回退链）。
type noopPolicy struct{}

func (noopPolicy) Name() string                                  { return "noop" }
func (noopPolicy) Pick(string, string, string, []*Instance) (string, error) { return "", ErrNoPolicyDecision }

func mkSelector() *Selector {
	return New([]*Instance{
		{ID: "a", Running: 10, KVUsed: 0.9, Healthy: true},
		{ID: "b", Running: 5, KVUsed: 0.2, Healthy: true},
		{ID: "c", Running: 20, KVUsed: 0.1, Healthy: true},
	})
}

// 策略接管：内置 lowest-load 会选 b（running=5）；kv-aware 按最低 KV 占用选 c。
func TestPolicyTakesOver(t *testing.T) {
	s := mkSelector()
	// 无策略：内置链 → b（running 最低）
	id, err := s.Pick("", "", "")
	if err != nil || id != "b" {
		t.Fatalf("内置链应选 b: %s %v", id, err)
	}
	// 注册 kv-aware → c（KV 空闲率最高）
	s.Policy = kvAwarePolicy{}
	id2, err := s.Pick("", "", "")
	if err != nil || id2 != "c" {
		t.Fatalf("kv-aware 应选 c: %s %v", id2, err)
	}
}

// 策略放弃 → 回退内置链（服务不中断）。
func TestPolicyFallbackOnNoDecision(t *testing.T) {
	s := mkSelector()
	s.Policy = noopPolicy{}
	id, err := s.Pick("", "", "")
	if err != nil {
		t.Fatalf("放弃策略应回退内置: %v", err)
	}
	if id != "b" {
		t.Fatalf("回退后应走内置链选 b: %s", id)
	}
}

// ghostPolicy 永远选不存在的实例 ID（验证 Selector 的目标校验回退）。
type ghostPolicy struct{}

func (ghostPolicy) Name() string { return "ghost" }
func (ghostPolicy) Pick(string, string, string, []*Instance) (string, error) {
	return "ghost-instance", nil
}

// 策略选无效目标（不存在/失联）→ 回退内置链（不得路由到坏节点）。
func TestPolicyInvalidTargetFallback(t *testing.T) {
	s := mkSelector()
	s.Policy = ghostPolicy{}
	id, err := s.Pick("", "", "")
	if err != nil {
		t.Fatalf("应回退: %v", err)
	}
	if id != "b" {
		t.Fatalf("无效目标应被拒后走内置: %s", id)
	}
	// 失联实例（Healthy=false）：候选池本就过滤，策略收不到 → 也回退
	s2 := mkSelector()
	s2.instances[0].Healthy = false // a 掉线
	s2.Policy = badPolicyAll{}
	id2, err2 := s2.Pick("", "", "")
	if err2 != nil || (id2 != "b" && id2 != "c") {
		t.Fatalf("a 掉线后候选应为 b/c: %s %v", id2, err2)
	}
}

// badPolicyAll 选最后一个候选（b/c 中验证候选池过滤生效）。
type badPolicyAll struct{}

func (badPolicyAll) Name() string { return "badall" }
func (badPolicyAll) Pick(_ string, _ string, _ string, cands []*Instance) (string, error) {
	if len(cands) == 0 {
		return "", ErrNoPolicyDecision
	}
	return cands[len(cands)-1].ID, nil
}

// 策略名记录（可观测）。
func TestPolicyName(t *testing.T) {
	var p Policy = kvAwarePolicy{}
	if !strings.Contains(p.Name(), "kv") {
		t.Fatal("策略应带名")
	}
	if !errors.Is(ErrNoPolicyDecision, ErrNoPolicyDecision) {
		t.Fatal("哨兵错误自洽")
	}
}
