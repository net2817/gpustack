package sched

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"ai-stack-cloud/internal/node"
	"ai-stack-cloud/internal/store"
)

// PRD v2.0 §三：调度决策时间 ≤500ms（专项计时）。
// 场景：8 节点 × 8 卡集群，单卡与 8 卡两种请求各 200 次，p99 ≤ 500ms。
func TestScheduleLatencyUnder500ms(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "sched-latency.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	reg := node.New(s.DB)
	sch := New(reg, s.DB)

	// 8 节点 × 8 卡（模拟两地一云的规模化目标）
	for ni := 0; ni < 8; ni++ {
		gpus := make([]node.GPU, 8)
		for gi := range gpus {
			gpus[gi] = gpu(gi, "H100", 81920, 0)
		}
		mkNode(t, reg, fmt.Sprintf("node-%d", ni), gpus, nil)
	}

	lat := func(gpus int) {
		var xs []float64
		for i := 0; i < 200; i++ {
			req := Request{
				Model: fmt.Sprintf("m-%d", i), Shape: shape8B(), Engine: "vllm",
				GPUs: gpus, PortOwner: fmt.Sprintf("inst-%d-%d", gpus, i),
			}
			t0 := time.Now()
			plan, rej := sch.Schedule(req)
			dt := time.Since(t0)
			if rej != nil {
				t.Fatalf("%d 卡第 %d 次调度被拒: %s", gpus, i, rej.Reason)
			}
			if plan == nil {
				t.Fatalf("%d 卡第 %d 次无 plan", gpus, i)
			}
			xs = append(xs, float64(dt.Microseconds())/1000)
		}
		// 排序取 p50/p99
		for i := 1; i < len(xs); i++ {
			for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
				xs[j], xs[j-1] = xs[j-1], xs[j]
			}
		}
		p50 := xs[len(xs)/2]
		p99 := xs[len(xs)-1-min(len(xs)/100, len(xs)-1)]
		t.Logf("%d 卡调度 ×200：p50=%.3fms p99=%.3fms max=%.3fms", gpus, p50, p99, xs[len(xs)-1])
		if p99 > 500 {
			t.Errorf("%d 卡调度 p99=%.3fms 超过 500ms 验收线", gpus, p99)
		}
	}
	lat(1)
	lat(8)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
