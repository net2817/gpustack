package deployment

import (
	"strings"
	"testing"
	"time"
)

// F-D1-03 变体部署端到端：RegisterVariant → 部署 version=fp8 →
// 调度按变体 Bits 分算、launcher 参数带 --quantization fp8、模型路径指向主版本目录、
// 路由名 = 部署名（变体天然隔离）。
func TestVariantDeployment(t *testing.T) {
	env := newEnv(t)
	// 登记变体（主模型 qwen@v1 已在 newEnv 导入并 ready）
	if _, err := env.repo.RegisterVariant("qwen", "v1", "fp8"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, env.store, Spec{Name: "qwen-fp8", Model: "qwen", Version: "fp8", Replicas: 1})
	if err := env.ctrl.Reconcile(); err != nil {
		t.Fatal(err)
	}
	// 第二轮探活 → running
	env.ctrl.Reconcile()
	d, _ := env.store.Get("qwen-fp8")
	if d.Status != StatusRunning {
		t.Fatalf("变体部署应 running，得到 %s（%s）", d.Status, d.Message)
	}
	if len(env.launch.started) != 1 {
		t.Fatalf("应拉起 1 副本，得到 %d", len(env.launch.started))
	}
	rs := env.launch.started[0]
	// 权重路径指向主版本目录（变体行无独立目录）
	if !strings.HasSuffix(rs.ModelPath, "/qwen/v1") {
		t.Fatalf("变体部署权重路径应指向主版本 v1，得到 %s", rs.ModelPath)
	}
	// launcher 参数带 --quantization fp8
	found := false
	for i, a := range rs.ExtraArgs {
		if a == "--quantization" && i+1 < len(rs.ExtraArgs) && rs.ExtraArgs[i+1] == "fp8" {
			found = true
		}
	}
	if !found {
		t.Fatalf("fp8 变体应追加 --quantization fp8，参数: %v", rs.ExtraArgs)
	}
	// 路由名 = 部署名 qwen-fp8（与主版本部署隔离）
	rt := env.route("qwen-fp8")
	if len(rt) != 1 {
		t.Fatalf("qwen-fp8 路由应 1 target，得到 %d", len(rt))
	}
}

// 预量化型变体（int4）：无在线量化参数 → 不追加 --quantization
func TestVariantDeploymentNoQuantArg(t *testing.T) {
	env := newEnv(t)
	if _, err := env.repo.RegisterVariant("qwen", "v1", "int4"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, env.store, Spec{Name: "qwen-int4", Model: "qwen", Version: "int4", Replicas: 1})
	if err := env.ctrl.Reconcile(); err != nil {
		t.Fatal(err)
	}
	env.ctrl.Reconcile()
	if len(env.launch.started) != 1 {
		t.Fatalf("应拉起 1 副本，得到 %d", len(env.launch.started))
	}
	rs := env.launch.started[0]
	for i, a := range rs.ExtraArgs {
		if a == "--quantization" {
			t.Fatalf("int4 无在线量化，不应追加 --quantization: %v", rs.ExtraArgs)
		}
		_ = i
	}
}

// 变体调度：Bits=8 的 shape 请求被真实调度器接受并拉起（Bits 分算的正确性由
// modelctl 的 DeriveVariant/EstimateMB 测试覆盖；这里验证链路打通 + 变体行 bits 落库）。
func TestVariantSchedulingShape(t *testing.T) {
	env := newEnv(t)
	if _, err := env.repo.RegisterVariant("qwen", "v1", "fp8"); err != nil {
		t.Fatal(err)
	}
	m, err := env.repo.Get("qwen", "fp8")
	if err != nil {
		t.Fatal(err)
	}
	if m.Bits != 8 {
		t.Fatalf("变体行 bits 应 8，得到 %d", m.Bits)
	}
	mustCreate(t, env.store, Spec{Name: "qwen-fp8", Model: "qwen", Version: "fp8", Replicas: 1})
	if err := env.ctrl.Reconcile(); err != nil {
		t.Fatal(err)
	}
	env.ctrl.Reconcile()
	d, _ := env.store.Get("qwen-fp8")
	if d.Status != StatusRunning {
		t.Fatalf("变体部署应可正常调度拉起（running），得到 %s（%s）", d.Status, d.Message)
	}
}

// 变体下线：删变体部署不影响主版本部署
func TestVariantTeardownIndependent(t *testing.T) {
	env := newEnv(t)
	if _, err := env.repo.RegisterVariant("qwen", "v1", "fp8"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, env.store, Spec{Name: "qwen-main", Model: "qwen", Version: "v1", Replicas: 1})
	mustCreate(t, env.store, Spec{Name: "qwen-fp8", Model: "qwen", Version: "fp8", Replicas: 1})
	_ = env.ctrl.Reconcile()
	env.ctrl.Reconcile()
	// 删变体部署
	if err := env.ctrl.DeleteDeployment("qwen-fp8"); err != nil {
		t.Fatal(err)
	}
	_ = env.ctrl.Reconcile()
	env.ctrl.Reconcile()
	// 主版本部署仍在 running
	d, _ := env.store.Get("qwen-main")
	if d.Status != StatusRunning {
		t.Fatalf("主版本部署应不受影响仍 running，得到 %s", d.Status)
	}
	if _, err := env.store.Get("qwen-fp8"); err == nil {
		t.Fatal("变体部署应已删除")
	}
	_ = time.Now()
}
