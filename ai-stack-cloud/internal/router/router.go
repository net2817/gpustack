// Package router 实现智能路由（PRD F-C05）：在统一网关（cloudgw）之上按实例实时状态选后端。
//
// 规则：
//  1. prefix-cache 感知：路由到已缓存相同前缀的实例（提升多轮对话缓存命中 ≥30%）
//  2. 负载感知：按 running_requests 打分选最低
//  3. 会话亲和：同一 session 固定实例（sticky）
//  4. P/D 分离：prefill 与 decode 路由到不同池
package router

import (
	"fmt"
	"hash/fnv"
	"sort"
	"sync"
	"time"
)

// Instance 一个推理实例的实时状态。
type Instance struct {
	ID       string   // 实例标识（URL 或 pod 名）
	Role     string   // "prefill" / "decode" / "" （P/D 分离标记）
	Running  int64    // running_requests（引擎 /metrics）
	KVUsed   float64  // KV cache 使用率 0-1
	CachePfx []string // 已缓存的会话前缀哈希列表（引擎上报）
	Healthy  bool
}

// Selector 智能路由器。
type Selector struct {
	mu        sync.Mutex
	instances []*Instance
	sticky    map[string]string          // session 哈希 → 实例 ID
	prefixIdx map[string]map[string]bool // 前缀哈希 → 实例集合
	stickyTTL time.Duration
	lastTouch map[string]time.Time
	// PD 分离开关：启用时 prefill 请求选 prefill 池、decode 选 decode 池
	PDSeparation bool
	// F-I-02 KV/前缀感知路由策略位（N3）：nil = 内置策略（sticky→prefix→lowest-load）。
	// Policy 接管 Pick 决策（返回实例 ID 或 ErrNoPolicyDecision 交回内置）——
	// 14 卡规模默认不启用；启用开关灰度可配（cloudgw 侧 PolicyEnabled）。
	Policy Policy
}

// ErrNoPolicyDecision 策略不决策（交回内置链）。
var ErrNoPolicyDecision = fmt.Errorf("policy no decision")

// Policy 路由策略插槽（F-I-02）：实现返回目标实例 ID；返回 ErrNoPolicyDecision
// 表示本策略放弃决策（内置链继续）。输入为候选快照（策略不得修改）。
type Policy interface {
	Name() string
	// Pick 决策：sessionID/promptPrefix/wantRole 同内置语义；返回目标 ID。
	Pick(sessionID, promptPrefix, wantRole string, cands []*Instance) (string, error)
}

// New 创建路由器。
func New(instances []*Instance) *Selector {
	s := &Selector{
		instances: instances,
		sticky:    map[string]string{},
		prefixIdx: map[string]map[string]bool{},
		stickyTTL: 30 * time.Minute,
		lastTouch: map[string]time.Time{},
	}
	s.reindex()
	return s
}

// Update 更新实例状态（引擎心跳上报）。
func (s *Selector) Update(inst Instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, cur := range s.instances {
		if cur.ID == inst.ID {
			n := inst
			s.instances[i] = &n
			s.reindex()
			return
		}
	}
	n := inst
	s.instances = append(s.instances, &n)
	s.reindex()
}

// reindex 重建前缀索引（锁内调用）。
func (s *Selector) reindex() {
	s.prefixIdx = map[string]map[string]bool{}
	for _, in := range s.instances {
		for _, p := range in.CachePfx {
			if s.prefixIdx[p] == nil {
				s.prefixIdx[p] = map[string]bool{}
			}
			s.prefixIdx[p][in.ID] = true
		}
	}
}

// Pick 选择实例。
// 输入：sessionID（会话亲和，空 = 无会话）、promptPrefix（前缀哈希，空 = 无）、
// wantRole（P/D 分离时 "prefill"/"decode"，空 = 不区分）。
// 返回实例 ID；无可选时错误说明原因。
func (s *Selector) Pick(sessionID, promptPrefix, wantRole string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// 0. 策略插槽（F-I-02）：注册的策略先决策，放弃（ErrNoPolicyDecision）走内置链
	if s.Policy != nil {
		cands := s.candidates(wantRole)
		if id, err := s.Policy.Pick(sessionID, promptPrefix, wantRole, cands); err == nil {
			if in := s.byID(id); in != nil && in.Healthy {
				s.bind(sessionID, id)
				return id, nil
			}
		}
		// 策略失败/放弃 → 内置链（不中断服务）
	}

	// 1. 会话亲和：sticky 命中且健康 → 直接返回（多轮对话天然命中缓存）
	if sessionID != "" {
		if id, ok := s.sticky[sessionID]; ok {
			if in := s.byID(id); in != nil && in.Healthy && roleOK(in, wantRole) {
				s.lastTouch[sessionID] = time.Now()
				return id, nil
			}
			delete(s.sticky, sessionID) // 实例失联，重新选
		}
	}

	// 候选池（健康 + 角色匹配）
	cands := s.candidates(wantRole)
	if len(cands) == 0 {
		return "", fmt.Errorf("无可用实例（role=%s）", wantRole)
	}

	// 2. prefix-cache 感知：有已缓存该前缀的实例 → 在其中选负载最低
	if promptPrefix != "" {
		if set := s.prefixIdx[promptPrefix]; len(set) > 0 {
			var withCache []*Instance
			for _, in := range cands {
				if set[in.ID] {
					withCache = append(withCache, in)
				}
			}
			if len(withCache) > 0 {
				best := lowestLoad(withCache)
				s.bind(sessionID, best.ID)
				return best.ID, nil
			}
		}
	}

	// 3. 负载感知：running_requests 最低（平局随机/稳定排序）
	best := lowestLoad(cands)
	s.bind(sessionID, best.ID)
	return best.ID, nil
}

// bind 记录会话亲和（TTL 内有效）。
func (s *Selector) bind(sessionID, instID string) {
	if sessionID == "" {
		return
	}
	s.sticky[sessionID] = instID
	s.lastTouch[sessionID] = time.Now()
	// 顺带清理过期会话
	now := time.Now()
	for sid, t := range s.lastTouch {
		if now.Sub(t) > s.stickyTTL {
			delete(s.sticky, sid)
			delete(s.lastTouch, sid)
		}
	}
}

func (s *Selector) candidates(wantRole string) []*Instance {
	var out []*Instance
	for _, in := range s.instances {
		if in.Healthy && roleOK(in, wantRole) {
			out = append(out, in)
		}
	}
	return out
}

func roleOK(in *Instance, wantRole string) bool {
	if wantRole == "" {
		return true
	}
	return in.Role == wantRole
}

func (s *Selector) byID(id string) *Instance {
	for _, in := range s.instances {
		if in.ID == id {
			return in
		}
	}
	return nil
}

// lowestLoad 按 running_requests 最低选择（稳定排序保证可复现）。
func lowestLoad(cands []*Instance) *Instance {
	sorted := make([]*Instance, len(cands))
	copy(sorted, cands)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Running != sorted[j].Running {
			return sorted[i].Running < sorted[j].Running
		}
		return sorted[i].ID < sorted[j].ID
	})
	return sorted[0]
}

// HashPrefix 对 prompt 前缀做哈希（调用方取 prompt 前 N 字符传入）。
func HashPrefix(prefix string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(prefix))
	return fmt.Sprintf("%016x", h.Sum64())
}

// Stats 快照（控制台展示路由池状态）。
func (s *Selector) Stats() []Instance {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Instance, 0, len(s.instances))
	for _, in := range s.instances {
		out = append(out, *in)
	}
	return out
}
