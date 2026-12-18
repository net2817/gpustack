// Package autoscaler 实现推理感知扩缩容（PRD F-C06）。
//
// 规则：
//  1. 扩容信号：排队深度、KV cache 使用率、P99 延迟（任一超阈值即扩容）
//  2. 缩容信号：持续低负载且无排队（连续观察窗口内全部低）
//  3. 冷启动长的模型缩容更保守：冷却窗口 ≥10 分钟（可按模型配置更长）
//  4. 扩容步长不超过当前副本 2 倍
//  5. 支持缩到 0（空闲模型完全释放，请求到达时再拉起）
//
// 验收：压测 60s 内完成扩容（评估周期 10s × 1 轮即决策）；低峰 10 分钟内缩容。
package autoscaler

import (
	"fmt"
	"time"
)

// Signal 实时指标快照（由监控层按模型聚合上报）。
type Signal struct {
	QueueDepth int64   // 排队请求数
	KVUsage    float64 // KV cache 使用率 0-1
	P99Latency time.Duration
	Running    int64 // 当前 running requests
}

// Policy 单模型扩缩容策略。
type Policy struct {
	Model       string
	MinReplicas int // 缩容下限（可为 0，PRD 支持缩到 0）
	MaxReplicas int
	// 扩容阈值
	QueueDepthHigh int64         // 排队深度上限
	KVHigh         float64       // KV 使用率上限（0-1）
	P99High        time.Duration // P99 延迟上限
	// 缩容阈值与观察窗口
	QueueLow       int64         // 排队低水位（通常 0）
	KVLow          float64       // KV 低水位
	ScaleDownAfter time.Duration // 持续低负载多久才缩容（低峰 10 分钟内缩容 → ≤10min）
	Cooldown       time.Duration // 缩容冷却窗口（冷启动长的模型 ≥10min，PRD 硬性）
	// CurrentReplicas 当前副本数（外部状态，Tick 执行后同步）
	CurrentReplicas int
}

// Decision 决策。
type Decision struct {
	Model    string
	Action   string // scale-up / scale-down / hold
	From, To int
	Reason   string
}

// ScaleFunc 执行副本变更（由部署层注入：fake/k8s）。
type ScaleFunc func(model string, replicas int) error

// Scaler 扩缩容器。
type Scaler struct {
	policies map[string]*Policy
	scale    ScaleFunc

	// 内部状态
	lowSince  map[string]time.Time // 连续低负载起点
	lastScale map[string]time.Time // 上次缩容时间（冷却窗口）
	nowFn     func() time.Time
}

// New 创建。scale 由调用方注入。
func New(scale ScaleFunc) *Scaler {
	return &Scaler{
		policies:  map[string]*Policy{},
		scale:     scale,
		lowSince:  map[string]time.Time{},
		lastScale: map[string]time.Time{},
		nowFn:     time.Now,
	}
}

// SetPolicy 注册/更新策略。
func (s *Scaler) SetPolicy(p Policy) {
	if p.Cooldown < 10*time.Minute {
		p.Cooldown = 10 * time.Minute // PRD：冷启动长模型冷却 ≥10min
	}
	if p.MaxReplicas < p.MinReplicas {
		p.MaxReplicas = p.MinReplicas
	}
	s.policies[p.Model] = &p
}

// Evaluate 单模型评估一轮（纯决策，测试友好）。
func (s *Scaler) Evaluate(model string, sig Signal) Decision {
	p, ok := s.policies[model]
	if !ok {
		return Decision{Model: model, Action: "hold", Reason: "无策略"}
	}
	now := s.nowFn()
	cur := p.CurrentReplicas

	// ---------- 扩容判定（任一信号超阈值）----------
	needUp := (p.QueueDepthHigh > 0 && sig.QueueDepth > p.QueueDepthHigh) ||
		(p.KVHigh > 0 && sig.KVUsage > p.KVHigh) ||
		(p.P99High > 0 && sig.P99Latency > p.P99High)
	if needUp && cur < p.MaxReplicas {
		// 步长：不超过当前副本 2 倍（PRD），且至少 +1
		step := cur
		if step < 1 {
			step = 1
		}
		target := cur + step // ×2
		if target > p.MaxReplicas {
			target = p.MaxReplicas
		}
		s.lowSince[model] = time.Time{} // 扩容重置低负载计时
		p.CurrentReplicas = target      // 副本状态同步（决策即状态机推进）
		return Decision{Model: model, Action: "scale-up", From: cur, To: target,
			Reason: fmt.Sprintf("排队 %d（阈值 %d）/KV %.0f%%（阈值 %.0f%%）/P99 %s（阈值 %s）之一超限，步长 %d→%d（≤2×）",
				sig.QueueDepth, p.QueueDepthHigh, sig.KVUsage*100, p.KVHigh*100, sig.P99Latency, p.P99High, cur, target)}
	}

	// ---------- 缩容判定（持续低负载且无排队）----------
	low := sig.QueueDepth <= p.QueueLow && sig.KVUsage <= p.KVLow && sig.Running <= 1
	if low {
		if s.lowSince[model].IsZero() {
			s.lowSince[model] = now
		}
		if now.Sub(s.lowSince[model]) >= p.ScaleDownAfter {
			// 冷却窗口：上次缩容后必须等满 cooldown（冷启动保护）
			if last, ok := s.lastScale[model]; ok && now.Sub(last) < p.Cooldown {
				return Decision{Model: model, Action: "hold",
					Reason: fmt.Sprintf("低负载已 %s，但缩容冷却窗口未满（%s/%s）",
						now.Sub(s.lowSince[model]).Round(time.Second), now.Sub(last).Round(time.Second), p.Cooldown)}
			}
			target := cur - 1
			if target < p.MinReplicas {
				target = p.MinReplicas // 支持缩到 0
			}
			if target == cur {
				return Decision{Model: model, Action: "hold", Reason: fmt.Sprintf("已到下限 %d", p.MinReplicas)}
			}
			lowDur := now.Sub(s.lowSince[model]).Round(time.Second)
			s.lowSince[model] = time.Time{}
			s.lastScale[model] = now
			p.CurrentReplicas = target // 副本状态同步
			return Decision{Model: model, Action: "scale-down", From: cur, To: target,
				Reason: fmt.Sprintf("持续低负载 %s 且无排队，缩容 %d→%d（冷却 %s 后才可再缩）",
					lowDur, cur, target, p.Cooldown)}
		}
	} else {
		s.lowSince[model] = time.Time{} // 负载回升，重新计时
	}
	return Decision{Model: model, Action: "hold", Reason: "指标在安全区间"}
}

// Tick 一轮全量评估并执行（周期调用，如每 10s；压测 60s 内扩容 = 评估周期内决策+执行）。
func (s *Scaler) Tick(states map[string]Signal) []Decision {
	var out []Decision
	for model, sig := range states {
		d := s.Evaluate(model, sig)
		if d.Action == "scale-up" || d.Action == "scale-down" {
			if s.scale != nil {
				if err := s.scale(model, d.To); err != nil {
					d.Action = "hold"
					d.Reason = "执行失败: " + err.Error()
				}
			}
			// 更新当前副本（执行成功后同步策略状态）
			if d.Action == "scale-up" || d.Action == "scale-down" {
				if p, ok := s.policies[model]; ok {
					p.CurrentReplicas = d.To
				}
			}
		}
		out = append(out, d)
	}
	return out
}
