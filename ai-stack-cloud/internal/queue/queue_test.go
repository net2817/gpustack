package queue

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
)

func newQ(t *testing.T) *Queue {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return New(s.DB)
}

func entry(id, project, class string, gpus int) Entry {
	return Entry{ID: id, Project: project, Class: class, GPUs: gpus, Submitted: time.Now()}
}

// 无配额：直接放行。
func TestNoQuotaAdmits(t *testing.T) {
	q := newQ(t)
	pos, err := q.Submit(entry("j1", "proj-a", ClassInfer, 1))
	if err != nil {
		t.Fatal(err)
	}
	if pos != nil {
		t.Errorf("无配额应直接放行: %+v", pos)
	}
	if err := q.Start(entry("j1", "proj-a", ClassInfer, 1)); err != nil {
		t.Fatal(err)
	}
	_, running := q.Snapshot()
	if running["proj-a"] != 1 {
		t.Errorf("记账应为 1: %v", running)
	}
}

// 配额内放行、超配额排队，位置与 ETA 可查。
func TestQuotaQueueing(t *testing.T) {
	q := newQ(t)
	_ = q.SetQuota(Quota{Project: "proj-a", MaxJobs: 1})
	q.AvgTaskS = 600

	if pos, _ := q.Submit(entry("j1", "proj-a", ClassTrain, 1)); pos != nil {
		t.Error("配额内第一个应直接放行")
	}
	_ = q.Start(entry("j1", "proj-a", ClassTrain, 1))

	pos, err := q.Submit(entry("j2", "proj-a", ClassTrain, 1))
	if err != nil {
		t.Fatal(err)
	}
	if pos == nil || pos.Index != 0 || pos.Ahead != 0 {
		t.Fatalf("第二个应排队（位置 0）: %+v", pos)
	}
	if !strings.Contains(pos.Reason, "配额 1") {
		t.Errorf("排队原因应说明配额: %s", pos.Reason)
	}
	// 排队位置可查
	p, ok := q.PositionOf("j2")
	if !ok || p.Index != 0 {
		t.Errorf("PositionOf 应返回位置: %+v", p)
	}
	// 第三个排在 j2 后面
	pos3, _ := q.Submit(entry("j3", "proj-a", ClassTrain, 1))
	if pos3 == nil || pos3.Index != 1 || pos3.Ahead != 1 {
		t.Errorf("第三个应排位置 1: %+v", pos3)
	}
}

// 配额大的项目先获得资源（两个项目同时提交）。
func TestFairnessAcrossProjects(t *testing.T) {
	q := newQ(t)
	_ = q.SetQuota(Quota{Project: "small", MaxJobs: 1})
	_ = q.SetQuota(Quota{Project: "big", MaxJobs: 3})

	// 两项目同时提交 3 个任务
	for _, p := range []string{"small", "big"} {
		for i := 0; i < 3; i++ {
			pos, _ := q.Submit(entry(p+"-"+string(rune('1'+i)), p, ClassTrain, 1))
			if pos == nil {
				_ = q.Start(entry(p+"-"+string(rune('1'+i)), p, ClassTrain, 1))
			}
		}
	}
	_, running := q.Snapshot()
	// big 配额 3 → 3 个全跑；small 配额 1 → 1 个跑、2 个排队
	if running["big"] != 3 {
		t.Errorf("big 应跑 3: %v", running)
	}
	if running["small"] != 1 {
		t.Errorf("small 应跑 1: %v", running)
	}
	// small 释放 → 队首放行
	next, ok := q.Finish("small")
	if !ok || !strings.HasPrefix(next.ID, "small-") {
		t.Errorf("small 释放后应放行本队任务: %+v", next)
	}
}

// Finish 放行队首并记账。
func TestFinishPromotesNext(t *testing.T) {
	q := newQ(t)
	_ = q.SetQuota(Quota{Project: "p", MaxJobs: 1})
	_, _ = q.Submit(entry("j1", "p", ClassTrain, 1))
	_ = q.Start(entry("j1", "p", ClassTrain, 1))
	_, _ = q.Submit(entry("j2", "p", ClassTrain, 1))

	next, ok := q.Finish("p")
	if !ok || next.ID != "j2" {
		t.Fatalf("释放后应放行 j2: %+v", next)
	}
	_, running := q.Snapshot()
	if running["p"] != 1 {
		t.Errorf("放行后应记账 1: %v", running)
	}
	// j2 现在不再排队
	if _, ok := q.PositionOf("j2"); ok {
		t.Error("已放行任务不应仍在队列")
	}
}

// 推理抢占训练（F-C03 核心）。
func TestInferPreemptsTrain(t *testing.T) {
	q := newQ(t)
	_ = q.SetQuota(Quota{Project: "p", MaxJobs: 2})
	train := entry("tr-1", "p", ClassTrain, 1)
	_ = q.PersistJob(train, "running", "")
	_ = q.Start(train)
	_ = q.PersistJob(entry("tr-2", "p", ClassTrain, 1), "running", "")
	_ = q.Start(entry("tr-2", "p", ClassTrain, 1))

	victim, ok := q.Preempt("p")
	if !ok {
		t.Fatal("推理应能抢占训练")
	}
	if victim.ID != "tr-1" || victim.Class != ClassTrain {
		t.Errorf("被抢占的应是训练任务: %+v", victim)
	}
	// 被抢占任务回队首
	p, ok := q.PositionOf("tr-1")
	if !ok || p.Index != 0 {
		t.Errorf("被抢占任务应回队首: %+v", p)
	}
	// 状态机：preempted
	var status string
	if err := q.DB.QueryRow(`SELECT status FROM jobs WHERE id='tr-1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "preempted" {
		t.Errorf("DB 状态应为 preempted: %s", status)
	}
}

// 无训练任务可抢时不抢占。
func TestPreemptFailsGracefully(t *testing.T) {
	q := newQ(t)
	if _, ok := q.Preempt("p"); ok {
		t.Error("无运行训练任务不应抢占成功")
	}
}

// ETA 随前面任务数增长。
func TestETAGrows(t *testing.T) {
	q := newQ(t)
	_ = q.SetQuota(Quota{Project: "p", MaxJobs: 1})
	q.AvgTaskS = 600
	_ = q.Start(entry("r", "p", ClassTrain, 1))
	p1, _ := q.Submit(entry("j1", "p", ClassTrain, 1))
	p2, _ := q.Submit(entry("j2", "p", ClassTrain, 1))
	if p2.ETASeconds <= p1.ETASeconds {
		t.Errorf("排位越靠后 ETA 应越大: %d vs %d", p2.ETASeconds, p1.ETASeconds)
	}
	if p1.ETASeconds != 600 {
		t.Errorf("位置 0 的 ETA 应为一个平均任务时长: %d", p1.ETASeconds)
	}
}

// 项目用量统计（F-C10）。
func TestProjectUsage(t *testing.T) {
	q := newQ(t)
	_, err := q.DB.Exec(`INSERT INTO usage (ts, route, model, api_key_id, project, prompt_tokens, completion_tokens, requests)
		VALUES ('2026-12-16T00:00:00Z','r','m','k','proj-a',100,50,2)`)
	if err != nil {
		t.Fatal(err)
	}
	u, err := q.ProjectUsage("proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if u["requests"] != 2 || u["prompt_tokens"] != 100 || u["completion_tokens"] != 50 {
		t.Errorf("用量统计不符: %v", u)
	}
}

// ---- F-T-01 项目公平共享（N2，P0）：衰减 usage 决定排队序 ----

// baseTime fairshare 测试基准时刻。
var baseTime = time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

// 两项目同配额：A 历史占用多（大量 GPU·s），B 无历史 → 争抢时 B 排前。
func TestFairshare_HighUsageQueuesBehind(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "fs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	q := New(s.DB)
	q.NowFn = func() time.Time { return baseTime }
	q.SetFairshare(12 * time.Hour) // 半衰期可配（12h）
	_ = q.SetQuota(Quota{Project: "proj-heavy", MaxJobs: 1})
	_ = q.SetQuota(Quota{Project: "proj-fresh", MaxJobs: 1})

	// heavy 记账：5000 GPU·s（相当 8 卡跑 10 分钟）的新近样本
	q.RecordGPUSeconds("proj-heavy", 5000)

	// 排序语义直接验证（Submit 的配额放行路径与排序无关，见 TestFairshare_DisabledKeepsFIFO）
	e1 := Entry{ID: "j-heavy", Project: "proj-heavy", Class: ClassTrain, GPUs: 1, Submitted: baseTime.Add(-time.Second)}
	e2 := Entry{ID: "j-fresh", Project: "proj-fresh", Class: ClassTrain, GPUs: 1, Submitted: baseTime.Add(-time.Second)}
	q.mu.Lock()
	q.waiting = []Entry{e1, e2}
	q.reorderFairshare(baseTime)
	order := []string{q.waiting[0].ID, q.waiting[1].ID}
	q.mu.Unlock()
	if order[0] != "j-fresh" {
		t.Fatalf("无历史项目应排前: %v", order)
	}
}

// 衰减：同样 5000 GPU·s，48h 前的样本（12h 半衰期 → 1/16 权重）几乎不影响排序。
func TestFairshare_DecayAgesOut(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "fs2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	q := New(s.DB)
	q.NowFn = func() time.Time { return baseTime }
	q.SetFairshare(12 * time.Hour)
	// 48h 前的旧用量（现在时间向 baseTime 后挪 48h 模拟老化）
	old := baseTime.Add(-48 * time.Hour)
	q.NowFn = func() time.Time { return old }
	q.RecordGPUSeconds("proj-old", 5000)
	q.NowFn = func() time.Time { return baseTime }
	score := q.decayedScore("proj-old", baseTime)
	if score > 5000*0.1 { // 4 个半衰期 → 6.25%；容差 10%
		t.Fatalf("48h 旧用量应衰减到 <10%%: %.1f", score)
	}
	// 新鲜用量全额计分
	q.RecordGPUSeconds("proj-new", 5000)
	if s2 := q.decayedScore("proj-new", baseTime); s2 < 5000*0.99 {
		t.Fatalf("新鲜用量应近全额计分: %.1f", s2)
	}
}

// 类级序不变：推理任务仍在全部训练任务之前（F-C03 语义不破坏）。
func TestFairshare_ClassOrderPreserved(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "fs3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	q := New(s.DB)
	q.NowFn = func() time.Time { return baseTime }
	q.SetFairshare(0) // 默认 12h
	infer := Entry{ID: "j-inf", Project: "p-huge-usage", Class: ClassInfer, GPUs: 1, Submitted: baseTime}
	train := Entry{ID: "j-trn", Project: "p-fresh", Class: ClassTrain, GPUs: 1, Submitted: baseTime}
	q.RecordGPUSeconds("p-huge-usage", 99999) // 推理项目历史占用巨大
	q.mu.Lock()
	q.waiting = []Entry{train, infer}
	q.reorderFairshare(baseTime)
	first := q.waiting[0].ID
	q.mu.Unlock()
	if first != "j-inf" {
		t.Fatalf("类级序应保持（推理在前）: %s", first)
	}
}

// 未开启 fairshare：行为与原版完全一致（提交序）。
func TestFairshare_DisabledKeepsFIFO(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "fs4.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	q := New(s.DB)
	q.NowFn = func() time.Time { return baseTime }
	heavy := Entry{ID: "j-heavy", Project: "p-heavy", Class: ClassTrain, GPUs: 1, Submitted: baseTime.Add(-2 * time.Second)}
	fresh := Entry{ID: "j-fresh", Project: "p-fresh", Class: ClassTrain, GPUs: 1, Submitted: baseTime}
	q.RecordGPUSeconds("p-heavy", 999999)
	q.mu.Lock()
	q.waiting = []Entry{heavy, fresh}
	// 未调 SetFairshare → reorderFairshare 直接 return
	q.reorderFairshare(baseTime)
	order := []string{q.waiting[0].ID, q.waiting[1].ID}
	q.mu.Unlock()
	if order[0] != "j-heavy" {
		t.Fatalf("未开启 fairshare 应保持提交序: %v", order)
	}
}
