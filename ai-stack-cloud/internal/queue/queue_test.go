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
