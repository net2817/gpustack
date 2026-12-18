package deployment

import (
	"fmt"
	"testing"
	"time"

	"ai-stack-cloud/internal/modelctl"
)

func modelMeta(name, ver string) modelctl.Metadata {
	return modelctl.Metadata{Name: name, Version: ver, Source: "file:///tmp/" + name, ParamsB: 0.5, Bits: 16, CtxLen: 4096, Engine: "vllm"}
}

var backoffStep = time.Second

// F-D1-05 零停机滚动端到端：running 2 副本（v1）→ RollingStart(v2) →
// 每轮 RollingStep：追加新副本→ready→摘旧副本→……→旧副本清零收尾。
// 核心断言：任意时刻路由 target 数 ≥ 1（永不空 = 零停机）。
func TestRollingUpdateZeroDowntime(t *testing.T) {
	env := newEnv(t)
	// 新版本模型 ready（滚动目标）
	if _, err := env.repo.Import(modelMeta("qwen", "v2")); err != nil {
		t.Fatal(err)
	}
	if _, err := env.repo.WaitReady("qwen", "v2", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 2})
	if err := env.ctrl.Reconcile(); err != nil {
		t.Fatal(err)
	}
	env.ctrl.Reconcile() // running 2/2
	if err := env.ctrl.RollingStart("qwen-prod", "v2"); err != nil {
		t.Fatal(err)
	}
	emptyRoute := false
	for step := 0; step < 20; step++ {
		done, err := env.ctrl.RollingStep("qwen-prod")
		if err != nil {
			t.Fatalf("step%d: %v", step, err)
		}
		env.ctrl.Reconcile() // 新副本探活收敛
		rt := env.route("qwen-prod")
		if len(rt) == 0 {
			emptyRoute = true
		}
		if done {
			break
		}
		rows, _ := env.store.DB.Query(`SELECT replica_idx, status FROM deployment_replicas WHERE deployment='qwen-prod' ORDER BY replica_idx`)
		var states []string
		for rows.Next() {
			var i int
			var st string
			rows.Scan(&i, &st)
			states = append(states, fmt.Sprintf("#%d=%s", i, st))
		}
		rows.Close()
		t.Logf("step%d: replicas=%v", step, states)
		env.advance(backoffStep)
	}
	if emptyRoute {
		t.Fatal("滚动过程中路由出现空 target（违反零停机）")
	}
	d, _ := env.store.Get("qwen-prod")
	if d.Spec.Version != "v2" {
		t.Fatalf("滚动收尾后 Spec.Version 应 v2，得到 %s", d.Spec.Version)
	}
	if d.Rolling != nil {
		t.Fatalf("滚动状态应已清空: %+v", d.Rolling)
	}
	if d.Status != StatusRunning || d.Ready != 2 {
		t.Fatalf("滚动后应 running 2/2，得到 %s ready=%d", d.Status, d.Ready)
	}
	// 最终路由 2 targets
	if rt := env.route("qwen-prod"); len(rt) != 2 {
		t.Fatalf("滚动后路由应 2 targets，得到 %d", len(rt))
	}
}

// 滚动中止：追加副本全删、Spec.Version 保持旧版本、路由恢复旧副本
func TestRollingAbort(t *testing.T) {
	env := newEnv(t)
	if _, err := env.repo.Import(modelMeta("qwen", "v2")); err != nil {
		t.Fatal(err)
	}
	if _, err := env.repo.WaitReady("qwen", "v2", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, env.store, Spec{Name: "qwen-prod", Model: "qwen", Version: "v1", Replicas: 1})
	if err := env.ctrl.Reconcile(); err != nil {
		t.Fatal(err)
	}
	env.ctrl.Reconcile()
	if err := env.ctrl.RollingStart("qwen-prod", "v2"); err != nil {
		t.Fatal(err)
	}
	// 追加新副本（step 1）+ reconcile 探活
	_, _ = env.ctrl.RollingStep("qwen-prod")
	env.ctrl.Reconcile()
	// 中止
	if err := env.ctrl.AbortRolling("qwen-prod"); err != nil {
		t.Fatal(err)
	}
	d, _ := env.store.Get("qwen-prod")
	if d.Spec.Version != "v1" {
		t.Fatalf("中止后版本应保持 v1，得到 %s", d.Spec.Version)
	}
	if d.Rolling != nil {
		t.Fatalf("滚动状态应清空: %+v", d.Rolling)
	}
	// 旧副本仍在、追加副本已删
	kept := 0
	for _, r := range d.Replicas {
		if r.Index == 0 && r.Status == ReplicaRunning {
			kept++
		}
	}
	if kept != 1 {
		t.Fatalf("旧副本应保留 1 个 running，得到 %d", kept)
	}
	if rt := env.route("qwen-prod"); len(rt) != 1 {
		t.Fatalf("中止后路由应恢复 1 target（旧副本），得到 %d", len(rt))
	}
}
