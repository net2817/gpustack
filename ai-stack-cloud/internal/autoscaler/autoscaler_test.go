package autoscaler

import (
	"strings"
	"testing"
	"time"
)

// 扩容：排队深度超阈值 → 副本翻倍（步长 ≤2×）。
func TestScaleUpOnQueueDepth(t *testing.T) {
	s := New(nil)
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 8, CurrentReplicas: 2,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 10 * time.Minute})
	d := s.Evaluate("m", Signal{QueueDepth: 20, KVUsage: 0.5, P99Latency: time.Second})
	if d.Action != "scale-up" || d.To != 4 {
		t.Errorf("排队 20 应扩容 2→4: %+v", d)
	}
	if !strings.Contains(d.Reason, "≤2×") {
		t.Errorf("原因应说明步长规则: %s", d.Reason)
	}
}

// 扩容步长封顶：当前 5 副本最多到 10，即使 MaxReplicas 更大。
func TestScaleUpStepCap(t *testing.T) {
	s := New(nil)
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 32, CurrentReplicas: 5,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 10 * time.Minute})
	d := s.Evaluate("m", Signal{QueueDepth: 999})
	if d.To != 10 {
		t.Errorf("5 副本步长封顶应为 10: %+v", d)
	}
}

// 扩容到 MaxReplicas 封顶。
func TestScaleUpMaxCap(t *testing.T) {
	s := New(nil)
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 6, CurrentReplicas: 4,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 10 * time.Minute})
	d := s.Evaluate("m", Signal{QueueDepth: 100})
	if d.To != 6 {
		t.Errorf("应扩到上限 6: %+v", d)
	}
}

// KV 使用率与 P99 延迟同样触发扩容。
func TestScaleUpOnKVAndP99(t *testing.T) {
	s := New(nil)
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 8, CurrentReplicas: 1,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 10 * time.Minute})
	d := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.95})
	if d.Action != "scale-up" {
		t.Errorf("KV 95%% 应扩容: %+v", d)
	}
	d2 := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.5, P99Latency: 3 * time.Second})
	if d2.Action != "scale-up" {
		t.Errorf("P99 3s 应扩容: %+v", d2)
	}
}

// 缩容：持续低负载满观察窗 → 缩 1；冷却窗口 10 分钟内不再缩。
func TestScaleDownWithCooldown(t *testing.T) {
	base := time.Now()
	s := New(nil)
	s.nowFn = func() time.Time { return base }
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 8, CurrentReplicas: 3,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 5 * time.Minute})

	// 低负载开始
	d := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d.Action != "hold" {
		t.Errorf("低负载未满观察窗应 hold: %+v", d)
	}
	// 5 分钟后 → 缩容 3→2
	s.nowFn = func() time.Time { return base.Add(5 * time.Minute) }
	d = s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d.Action != "scale-down" || d.To != 2 {
		t.Fatalf("满观察窗应缩容: %+v", d)
	}
	// 立即再评估（仍低负载）：观察窗计时已被缩容重置 → hold（保守双保险）
	d2 := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d2.Action != "hold" {
		t.Errorf("缩容后应 hold: %+v", d2)
	}
	// 11 分钟后（冷却已满，低负载计时被上次缩容重置 → 需重新满观察窗）
	s.nowFn = func() time.Time { return base.Add(11 * time.Minute) }
	d3 := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d3.Action != "hold" {
		t.Errorf("缩容重置观察窗后应重新计时: %+v", d3)
	}
	// 再过 5 分钟 → 缩容 2→1
	s.nowFn = func() time.Time { return base.Add(16 * time.Minute) }
	d4 := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d4.Action != "scale-down" || d4.To != 1 {
		t.Errorf("冷却满+观察窗满应再缩容: %+v", d4)
	}
}

// 冷却窗口强制 ≥10 分钟（PRD 硬性），配置更短也会被抬到 10 分钟。
func TestCooldownFloor(t *testing.T) {
	s := New(nil)
	s.SetPolicy(Policy{Model: "m", MinReplicas: 0, MaxReplicas: 4, CurrentReplicas: 2,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 0, Cooldown: time.Minute}) // 只配 1 分钟 → 被抬到 10
	base := time.Now()
	s.nowFn = func() time.Time { return base }
	d0 := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d0.Action != "scale-down" || d0.To != 1 {
		t.Fatalf("观察窗 0 + 无冷却记录应立即缩容: %+v", d0)
	}
	// 9 分钟后（<10min 冷却）→ hold
	s.nowFn = func() time.Time { return base.Add(9 * time.Minute) }
	d := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d.Action != "hold" || !strings.Contains(d.Reason, "冷却") {
		t.Errorf("冷却窗口应 ≥10min（配置 1min 被抬升）: %+v", d)
	}
	// 10 分钟整后 → 可再缩
	s.nowFn = func() time.Time { return base.Add(10 * time.Minute) }
	d2 := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d2.Action != "scale-down" || d2.To != 0 {
		t.Errorf("冷却满应可再缩（→0）: %+v", d2)
	}
}

// 支持缩到 0（PRD）。
func TestScaleToZero(t *testing.T) {
	base := time.Now()
	s := New(nil)
	s.nowFn = func() time.Time { return base }
	s.SetPolicy(Policy{Model: "m", MinReplicas: 0, MaxReplicas: 4, CurrentReplicas: 1,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: time.Minute})
	_ = s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.02, Running: 0}) // 低负载计时起点
	s.nowFn = func() time.Time { return base.Add(time.Minute) }
	d := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.02, Running: 0})
	if d.Action != "scale-down" || d.To != 0 {
		t.Fatalf("应缩到 0: %+v", d)
	}
}

// 已在下限不再缩。
func TestHoldAtMinReplicas(t *testing.T) {
	s := New(nil)
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 4, CurrentReplicas: 1,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 0})
	d := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d.Action != "hold" || !strings.Contains(d.Reason, "下限") {
		t.Errorf("应在下限 hold: %+v", d)
	}
}

// 负载回升重置低负载计时。
func TestLoadSpikeResetsLowTimer(t *testing.T) {
	base := time.Now()
	s := New(nil)
	s.nowFn = func() time.Time { return base }
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 4, CurrentReplicas: 2,
		QueueDepthHigh: 10, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 5 * time.Minute})
	_ = s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	// 负载回升
	s.nowFn = func() time.Time { return base.Add(4 * time.Minute) }
	_ = s.Evaluate("m", Signal{QueueDepth: 3, KVUsage: 0.5, Running: 5})
	// 又回落：计时必须从头（4+4 分钟 < 5 分钟观察窗 不成立 → 需再等满 5 分钟）
	s.nowFn = func() time.Time { return base.Add(6 * time.Minute) }
	d := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d.Action != "hold" {
		t.Errorf("计时被重置后不应立即缩容: %+v", d)
	}
	s.nowFn = func() time.Time { return base.Add(11 * time.Minute) }
	d2 := s.Evaluate("m", Signal{QueueDepth: 0, KVUsage: 0.05, Running: 0})
	if d2.Action != "scale-down" {
		t.Errorf("重新满观察窗应缩容: %+v", d2)
	}
}

// Tick 执行链：决策 + 副本同步（压测 60s 内扩容：评估周期 10s，一轮决策即执行）。
func TestTickExecutesAndSyncs(t *testing.T) {
	var scaledModel string
	var scaledReplicas int
	s := New(func(model string, replicas int) error {
		scaledModel, scaledReplicas = model, replicas
		return nil
	})
	s.SetPolicy(Policy{Model: "qwen-8b", MinReplicas: 1, MaxReplicas: 8, CurrentReplicas: 2,
		QueueDepthHigh: 5, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 10 * time.Minute})
	ds := s.Tick(map[string]Signal{"qwen-8b": {QueueDepth: 50, KVUsage: 0.6, Running: 8}})
	if len(ds) != 1 || ds[0].Action != "scale-up" {
		t.Fatalf("应扩容: %+v", ds)
	}
	if scaledModel != "qwen-8b" || scaledReplicas != 4 {
		t.Errorf("ScaleFn 应被调用 2→4: %s %d", scaledModel, scaledReplicas)
	}
	// 状态同步：再一轮排队仍高 → 4→8
	ds = s.Tick(map[string]Signal{"qwen-8b": {QueueDepth: 50, KVUsage: 0.6, Running: 16}})
	if ds[0].From != 4 || ds[0].To != 8 {
		t.Errorf("第二轮应 4→8: %+v", ds[0])
	}
}

// 验收场景：压测突发流量 60s 内扩容（模拟 10s 评估周期 × 6 轮时间线）。
func TestBurstScaleWithin60s(t *testing.T) {
	now := time.Now()
	cur := now
	s := New(nil)
	s.nowFn = func() time.Time { return cur }
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 8, CurrentReplicas: 1,
		QueueDepthHigh: 5, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 10 * time.Minute})

	scaledAt := time.Duration(0)
	for i := 0; i < 6; i++ {
		cur = now.Add(time.Duration(i+1) * 10 * time.Second)
		d := s.Tick(map[string]Signal{"m": {QueueDepth: 30, KVUsage: 0.7, Running: 4}})[0]
		if d.Action == "scale-up" {
			scaledAt = cur.Sub(now)
			break
		}
	}
	if scaledAt == 0 {
		t.Fatal("突发流量应触发扩容")
	}
	if scaledAt > 60*time.Second {
		t.Errorf("扩容应在 60s 内触发: %v", scaledAt)
	}
}

// 低峰 10 分钟内缩容（验收）。
func TestLowPeakScaleDownWithin10Min(t *testing.T) {
	now := time.Now()
	cur := now
	s := New(nil)
	s.nowFn = func() time.Time { return cur }
	s.SetPolicy(Policy{Model: "m", MinReplicas: 1, MaxReplicas: 8, CurrentReplicas: 2,
		QueueDepthHigh: 5, KVHigh: 0.9, P99High: 2 * time.Second,
		QueueLow: 0, KVLow: 0.1, ScaleDownAfter: 5 * time.Minute})

	scaledAt := time.Duration(0)
	for i := 0; i < 60; i++ {
		cur = now.Add(time.Duration(i+1) * 10 * time.Second)
		d := s.Tick(map[string]Signal{"m": {QueueDepth: 0, KVUsage: 0.05, Running: 0}})[0]
		if d.Action == "scale-down" {
			scaledAt = cur.Sub(now)
			break
		}
	}
	if scaledAt == 0 {
		t.Fatal("低峰应触发缩容")
	}
	if scaledAt > 10*time.Minute {
		t.Errorf("低峰缩容应在 10 分钟内: %v", scaledAt)
	}
}
