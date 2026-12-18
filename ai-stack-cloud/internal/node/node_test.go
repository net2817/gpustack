package node

import (
	"path/filepath"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
)

func newReg(t *testing.T) *Registry {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return New(s.DB)
}

func n1(id string, labels map[string]string) Node {
	return Node{
		ID: id, Hostname: id + ".hospital.local", Mode: "baremetal",
		Labels: labels,
		GPUs: []GPU{{Index: 0, Model: "NVIDIA H100", VramMB: 81920, UsedMB: 1024,
			Driver: "535.183", TempC: 45, PowerW: 300, UtilPct: 10}},
		AgentVersion: "1.0.0",
	}
}

// 心跳纳管新节点 + 二次心跳不覆盖标签。
func TestHeartbeatRegisterAndKeepLabels(t *testing.T) {
	r := newReg(t)
	if err := r.Heartbeat(n1("node-a", map[string]string{"pool": "infer"})); err != nil {
		t.Fatal(err)
	}
	if err := r.Heartbeat(n1("node-b", map[string]string{"pool": "train"})); err != nil {
		t.Fatal(err)
	}
	nodes, _ := r.List(nil)
	if len(nodes) != 2 {
		t.Fatalf("应纳管 2 台，得到 %d", len(nodes))
	}
	// 云端运营改标签后，心跳不得覆盖
	if err := r.SetLabels("node-a", map[string]string{"pool": "infer", "zone": "hzz"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Heartbeat(n1("node-a", map[string]string{"pool": "infer"})); err != nil {
		t.Fatal(err)
	}
	nodes, _ = r.List(map[string]string{"zone": "hzz"})
	if len(nodes) != 1 || nodes[0].ID != "node-a" {
		t.Errorf("运营标签应保留且可按标签过滤: %+v", nodes)
	}
}

// 心跳恢复失联节点。
func TestHeartbeatRevivesLostNode(t *testing.T) {
	r := newReg(t)
	if err := r.Heartbeat(n1("node-a", nil)); err != nil {
		t.Fatal(err)
	}
	// 时间前进 61s → Sweep 标记 unavailable
	base := time.Now()
	r.NowFn = func() time.Time { return base.Add(61 * time.Second) }
	lost, _ := r.Sweep()
	if len(lost) != 1 || lost[0] != "node-a" {
		t.Fatalf("失联 60s 应标记 unavailable: %v", lost)
	}
	nodes, _ := r.List(nil)
	if nodes[0].Status != "unavailable" {
		t.Errorf("状态应为 unavailable: %s", nodes[0].Status)
	}
	// 台账仍在（不删除，不立即回收任务）
	if len(nodes) != 1 {
		t.Error("失联节点台账应保留")
	}
	// agent 恢复心跳 → online
	if err := r.Heartbeat(n1("node-a", nil)); err != nil {
		t.Fatal(err)
	}
	nodes, _ = r.List(nil)
	if nodes[0].Status != "online" {
		t.Errorf("心跳后应恢复 online: %s", nodes[0].Status)
	}
}

// 未失联不误标。
func TestSweepKeepsFreshNodes(t *testing.T) {
	r := newReg(t)
	if err := r.Heartbeat(n1("node-a", nil)); err != nil {
		t.Fatal(err)
	}
	lost, _ := r.Sweep()
	if len(lost) != 0 {
		t.Errorf("刚心跳过的节点不应被标记: %v", lost)
	}
}

// 状态刷新延迟 <30s：心跳后 30s 内 List 可见最新指标。
func TestMetricsRefreshLatency(t *testing.T) {
	r := newReg(t)
	report := n1("node-a", nil)
	report.GPUs[0].UtilPct = 87
	if err := r.Heartbeat(report); err != nil {
		t.Fatal(err)
	}
	nodes, _ := r.List(nil)
	if nodes[0].GPUs[0].UtilPct != 87 {
		t.Errorf("最新利用率应立即可见: %+v", nodes[0].GPUs[0])
	}
	// last_seen 距现在 <30s
	seen, err := time.Parse(time.RFC3339, nodes[0].LastSeen)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(seen); d >= 30*time.Second {
		t.Errorf("状态刷新延迟应 <30s: %v", d)
	}
}
