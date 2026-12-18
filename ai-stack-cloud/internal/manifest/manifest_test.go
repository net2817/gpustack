package manifest

import (
	"strings"
	"testing"
)

// manifest_test.go：F-D1-02 验收——清单提交→编排计划→幂等执行；校验拒绝。

const validYAML = `apiVersion: prime/v1
kind: ModelDeployment
metadata:
  name: med-qwen
  project: hospital-a
model:
  name: qwen2.5-0.5b-instruct
  version: hf-v1
  source: hf://Qwen/Qwen2.5-0.5B-Instruct
  engine: vllm
  ctx_len: 32768
deploy:
  replicas: 1
  gpus_per_replica: 1
  gpu_mem_util: 0.9
`

// 解析 + 计划：模型缺失 → import + deploy 两步。
func TestParseAndPlan_ModelMissing(t *testing.T) {
	m, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if m.Metadata.Name != "med-qwen" || m.Model.Name != "qwen2.5-0.5b-instruct" {
		t.Fatalf("解析字段错: %+v", m.Metadata)
	}
	ex := Executor{
		ModelExists: func(name, version string) (bool, error) { return false, nil },
	}
	p, err := m.BuildPlan(ex)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 2 || p.Steps[0] != "import-model" || p.Steps[1] != "create-deployment" {
		t.Fatalf("计划应为 import→deploy: %v", p.Steps)
	}
	if !strings.Contains(p.AuditMsg, "name=med-qwen") || !strings.Contains(p.AuditMsg, "qwen2.5-0.5b-instruct@hf-v1") {
		t.Fatalf("审计消息应含关键域: %s", p.AuditMsg)
	}
}

// 幂等重提交：模型已存在 → 只有 create-deployment。
func TestPlan_IdempotentResubmit(t *testing.T) {
	m, _ := Parse([]byte(validYAML))
	ex := Executor{
		ModelExists: func(name, version string) (bool, error) { return true, nil },
	}
	p, err := m.BuildPlan(ex)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 1 || p.Steps[0] != "create-deployment" {
		t.Fatalf("模型已存在应跳过导入: %v", p.Steps)
	}
}

// 模型已存在但清单无 source → 合法（引用既有模型）。
func TestPlan_ExistingModelNoSource(t *testing.T) {
	y := strings.Replace(validYAML, "  source: hf://Qwen/Qwen2.5-0.5B-Instruct\n", "", 1)
	m, err := Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	ex := Executor{
		ModelExists: func(name, version string) (bool, error) { return true, nil },
	}
	if _, err := m.BuildPlan(ex); err != nil {
		t.Fatalf("引用既有模型应合法: %v", err)
	}
}

// 模型不存在且无 source → 明确拒绝。
func TestPlan_MissingModelNoSourceRejected(t *testing.T) {
	y := strings.Replace(validYAML, "  source: hf://Qwen/Qwen2.5-0.5B-Instruct\n", "", 1)
	m, _ := Parse([]byte(y))
	ex := Executor{
		ModelExists: func(name, version string) (bool, error) { return false, nil },
	}
	if _, err := m.BuildPlan(ex); err == nil {
		t.Fatal("模型缺失且无 source 应拒绝")
	}
}

// Apply 全链：import 带正确字段、deploy 带正确字段（捕获 JSON 断言）。
func TestApply_StepsExecutedInOrder(t *testing.T) {
	m, _ := Parse([]byte(validYAML))
	var imported, deployed bool
	var deployName string
	ex := Executor{
		ModelExists: func(name, version string) (bool, error) { return false, nil },
		ImportModel: func(raw []byte) error {
			imported = true
			if !strings.Contains(string(raw), `"name":"qwen2.5-0.5b-instruct"`) || !strings.Contains(string(raw), `"version":"hf-v1"`) {
				t.Fatalf("导入参数错: %s", raw)
			}
			return nil
		},
		CreateDeployment: func(raw []byte) error {
			deployed = true
			deployName = string(raw)
			if !strings.Contains(deployName, `"name":"med-qwen"`) || !strings.Contains(deployName, `"replicas":1`) {
				t.Fatalf("部署参数错: %s", deployName)
			}
			return nil
		},
	}
	p, err := m.Apply(ex)
	if err != nil {
		t.Fatal(err)
	}
	if !imported || !deployed {
		t.Fatalf("两步都应执行: imported=%v deployed=%v", imported, deployed)
	}
	if len(p.Steps) != 2 {
		t.Fatalf("计划步数: %v", p.Steps)
	}
	_ = deployName
}

// Apply 中途失败：错误带 step 前缀（可定位）。
func TestApply_StepFailureWrapped(t *testing.T) {
	m, _ := Parse([]byte(validYAML))
	ex := Executor{
		ModelExists: func(name, version string) (bool, error) { return false, nil },
		ImportModel: func(raw []byte) error { return stringsAsError("sha 不符") },
	}
	_, err := m.Apply(ex)
	if err == nil || !strings.Contains(err.Error(), "step import-model") {
		t.Fatalf("错误应带 step 前缀: %v", err)
	}
}

// 校验拒绝：apiVersion/kind/名称规范/replicas 越界/source 无 scheme。
func TestParse_Validations(t *testing.T) {
	if _, err := Parse([]byte(strings.Replace(validYAML, "prime/v1", "v1", 1))); err == nil {
		t.Error("apiVersion 错应拒绝")
	}
	if _, err := Parse([]byte(strings.Replace(validYAML, "ModelDeployment", "Foo", 1))); err == nil {
		t.Error("kind 错应拒绝")
	}
	if _, err := Parse([]byte(strings.Replace(validYAML, "name: med-qwen", "name: Med_Qwen!", 1))); err == nil {
		t.Error("名称不合规应拒绝")
	}
	if _, err := Parse([]byte(strings.Replace(validYAML, "replicas: 1", "replicas: 100", 1))); err == nil {
		t.Error("replicas 越界应拒绝")
	}
	if _, err := Parse([]byte(strings.Replace(validYAML, "hf://Qwen/Qwen2.5-0.5B-Instruct", "Qwen/Qwen2.5-0.5B-Instruct", 1))); err == nil {
		t.Error("source 无 scheme 应拒绝")
	}
}

// 内联 autoscale 段 → 计划含 set-autoscale，raw 透传。
func TestAutoscaleInline(t *testing.T) {
	y := validYAML + `autoscale:
  enabled: true
  min_replicas: 0
  max_replicas: 2
  scale_down_after_s: 60
`
	m, err := Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	ex := Executor{
		ModelExists:      func(name, version string) (bool, error) { return true, nil },
		CreateDeployment: func(raw []byte) error { return nil },
	}
	p, err := m.BuildPlan(ex)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != 2 || p.Steps[1] != "set-autoscale" {
		t.Fatalf("计划应含 set-autoscale: %v", p.Steps)
	}
	if !strings.Contains(string(m.autoscaleRaw), "min_replicas: 0") {
		t.Fatalf("autoscale raw 透传错: %s", m.autoscaleRaw)
	}
	// Apply：SetAutoscale 收到透传
	var got string
	ex.SetAutoscale = func(dep string, raw []byte) error {
		got = string(raw)
		return nil
	}
	if _, err := m.Apply(ex); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "enabled: true") {
		t.Fatalf("SetAutoscale 未收到透传: %s", got)
	}
}

func stringsAsError(s string) error { return &strErr{s} }

type strErr struct{ msg string }

func (e *strErr) Error() string { return e.msg }
