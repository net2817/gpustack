package sched

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack-cloud/internal/node"
	"ai-stack-cloud/internal/store"
)

func setup(t *testing.T) (*node.Registry, *Scheduler) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	reg := node.New(s.DB)
	return reg, New(reg, s.DB)
}

func gpu(index int, model string, total, used int64) node.GPU {
	return node.GPU{Index: index, Model: model, VramMB: total, UsedMB: used, Driver: "535.183"}
}

func mkNode(t *testing.T, reg *node.Registry, id string, gpus []node.GPU, labels map[string]string) {
	n := node.Node{ID: id, Hostname: id, Mode: "baremetal", Labels: labels, GPUs: gpus}
	if err := reg.Heartbeat(n); err != nil {
		t.Fatal(err)
	}
}

func shape8B() ModelShape {
	return ModelShape{ParamsB: 8, Bits: 16, Layers: 32, KVHeads: 8, HeadDim: 128, CtxLen: 16384}
}

// 估算：8B bf16 单卡 ≈ 权重16GB + KV + 激活，×1.2 后落在合理区间。
func TestEstimate8B(t *testing.T) {
	mb, detail := EstimateMB("vllm", shape8B(), 1)
	// 权重 16000MB/卡 + KV(2*32*8*128*16384*2/1e6≈1074) + 1536 ≈ 18610 → ×1.03 ×1.2 ≈ 23000
	if mb < 20000 || mb > 26000 {
		t.Errorf("8B 估算异常: %dMB（%s）", mb, detail)
	}
	if !strings.Contains(detail, "1.2") {
		t.Errorf("估算明细应含安全系数说明: %s", detail)
	}
}

// 估算按引擎区分（激活项不同）。
func TestEstimateEngineDiffers(t *testing.T) {
	a, _ := EstimateMB("vllm", shape8B(), 1)
	b, _ := EstimateMB("mindspore", shape8B(), 1)
	if a == b {
		t.Error("不同引擎估算应不同")
	}
}

// 单卡调度成功 + 端口在池内。
func TestScheduleSingleGPU(t *testing.T) {
	reg, sch := setup(t)
	mkNode(t, reg, "n1", []node.GPU{gpu(0, "NVIDIA H100", 81920, 1024)}, nil)
	plan, rej := sch.Schedule(Request{Model: "qwen-8b", Shape: shape8B(), Engine: "vllm", GPUs: 1, PortOwner: "inst-1"})
	if rej != nil {
		t.Fatalf("应调度成功: %+v", rej)
	}
	if plan.NodeID != "n1" || len(plan.GPUIndexes) != 1 || plan.Port < 40000 || plan.Port > 41000 {
		t.Errorf("方案不符: %+v", plan)
	}
}

// 硬约束：显存不足给出明确原因。
func TestRejectWithClearReason(t *testing.T) {
	reg, sch := setup(t)
	mkNode(t, reg, "n1", []node.GPU{gpu(0, "NVIDIA RTX 3090", 24576, 23600)}, nil)
	_, rej := sch.Schedule(Request{Model: "qwen-8b", Shape: shape8B(), Engine: "vllm", GPUs: 1, PortOwner: "i"})
	if rej == nil {
		t.Fatal("显存不足应拒绝")
	}
	if !strings.Contains(rej.Reason, "显存不足") || !strings.Contains(rej.Reason, "差 1 卡") {
		t.Errorf("拒绝原因应明确: %s", rej.Reason)
	}
}

// 标签约束（C01 按标签调度）。
func TestScheduleWithLabels(t *testing.T) {
	reg, sch := setup(t)
	mkNode(t, reg, "infer-1", []node.GPU{gpu(0, "H100", 81920, 0)}, map[string]string{"pool": "infer"})
	mkNode(t, reg, "train-1", []node.GPU{gpu(0, "H100", 81920, 0)}, map[string]string{"pool": "train"})
	plan, rej := sch.Schedule(Request{Model: "m", Shape: shape8B(), Engine: "vllm", GPUs: 1,
		Labels: map[string]string{"pool": "infer"}, PortOwner: "i"})
	if rej != nil {
		t.Fatalf("标签调度应成功: %+v", rej)
	}
	if plan.NodeID != "infer-1" {
		t.Errorf("应选中 infer-1: %s", plan.NodeID)
	}
}

// 失联节点不参与调度。
func TestLostNodeExcluded(t *testing.T) {
	reg, sch := setup(t)
	mkNode(t, reg, "n1", []node.GPU{gpu(0, "H100", 81920, 0)}, nil)
	// 标记失联（时间前进 + Sweep）
	base := time.Now()
	reg.NowFn = func() time.Time { return base.Add(61 * time.Second) }
	if _, err := reg.Sweep(); err != nil {
		t.Fatal(err)
	}
	_, rej := sch.Schedule(Request{Model: "m", Shape: shape8B(), Engine: "vllm", GPUs: 1, PortOwner: "i"})
	if rej == nil || !strings.Contains(rej.Reason, "失联") {
		t.Errorf("失联节点应被排除并说明: %+v", rej)
	}
}

// 8 卡成组：优先同节点；单节点只有 4 卡时跨 2 台。
func TestScheduleEightGPUsSameNodeFirst(t *testing.T) {
	reg, sch := setup(t)
	g8 := func() []node.GPU {
		g := make([]node.GPU, 8)
		for i := range g {
			g[i] = gpu(i, "H100", 81920, 0)
		}
		return g
	}
	mkNode(t, reg, "big", g8(), nil)
	mkNode(t, reg, "other", g8(), nil)
	plan, rej := sch.Schedule(Request{Model: "70b", Shape: ModelShape{ParamsB: 70, Bits: 16, Layers: 80, KVHeads: 8, HeadDim: 128, CtxLen: 8192},
		Engine: "vllm", GPUs: 8, PortOwner: "i"})
	if rej != nil {
		t.Fatalf("8 卡应成功: %+v", rej)
	}
	if plan.NodeID != "big" || len(plan.GPUIndexes) != 8 || plan.CrossNode != 0 {
		t.Errorf("应同节点 8 卡: %+v", plan)
	}
}

func TestScheduleEightGPUsCrossTwoNodes(t *testing.T) {
	reg, sch := setup(t)
	g4 := func() []node.GPU {
		g := make([]node.GPU, 4)
		for i := range g {
			g[i] = gpu(i, "H100", 81920, 0)
		}
		return g
	}
	mkNode(t, reg, "a", g4(), nil)
	mkNode(t, reg, "b", g4(), nil)
	plan, rej := sch.Schedule(Request{Model: "70b", Shape: ModelShape{ParamsB: 70, Bits: 16, Layers: 80, KVHeads: 8, HeadDim: 128, CtxLen: 8192},
		Engine: "vllm", GPUs: 8, PortOwner: "i"})
	if rej != nil {
		t.Fatalf("2 台 × 4 卡应成功: %+v", rej)
	}
	if len(plan.GPUIndexes) != 8 || plan.CrossNode != 1 {
		t.Errorf("应为跨 1 边的 8 卡组: %+v", plan)
	}
}

// 端口持久化：两次分配不冲突；"重启"（新调度器同库）不复用已分配端口。
func TestPortPersistence(t *testing.T) {
	reg, sch := setup(t)
	mkNode(t, reg, "n1", []node.GPU{gpu(0, "H100", 81920, 0)}, nil)
	p1, _ := sch.allocPort("n1", "inst-1")
	p2, _ := sch.allocPort("n1", "inst-2")
	if p1 == p2 {
		t.Fatalf("两次分配端口冲突: %d", p1)
	}
	// 重启：新 Scheduler 实例（模拟进程重启）读同一库
	sch2 := New(reg, sch.DB)
	p3, err := sch2.allocPort("n1", "inst-3")
	if err != nil {
		t.Fatal(err)
	}
	if p3 == p1 || p3 == p2 {
		t.Errorf("重启后端口复用冲突: %d 与 %d/%d", p3, p1, p2)
	}
	ports, _ := sch.PortsOf("n1")
	if len(ports) != 3 {
		t.Errorf("台账应有 3 条分配: %v", ports)
	}
	// 释放后不再与在用端口冲突（复用哪一端口取决于分配策略，不强制）
	_ = sch.ReleasePort("n1", p1)
	p4, err := sch.allocPort("n1", "inst-4")
	if err != nil {
		t.Fatal(err)
	}
	if p4 == p2 || p4 == p3 {
		t.Errorf("释放后分配仍与在用端口冲突: %d（在用 %d/%d）", p4, p2, p3)
	}
}

// 需求卡数超过全池容量 → 明确拒绝。
func TestRejectMoreGPUsThanPool(t *testing.T) {
	reg, sch := setup(t)
	mkNode(t, reg, "n1", []node.GPU{gpu(0, "H100", 81920, 0), gpu(1, "H100", 81920, 0)}, nil)
	_, rej := sch.Schedule(Request{Model: "m", Shape: shape8B(), Engine: "vllm", GPUs: 8, PortOwner: "i"})
	if rej == nil {
		t.Fatal("超出池容量应拒绝")
	}
	if !strings.Contains(rej.Reason, "还差") {
		t.Errorf("拒绝应说明差多少卡: %s", rej.Reason)
	}
}
