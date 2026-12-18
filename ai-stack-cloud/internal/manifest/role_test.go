package manifest

import (
	"strings"
	"testing"
)

// role_test.go：F-I-03 清单 role 声明（v5.2.3 验收：P/D 拆分清单演示部署）。

const pdManifest = `apiVersion: prime/v1
kind: ModelDeployment
metadata:
  name: qwen-pd-pre
  project: demo
model:
  name: qwen2.5-0.5b-instruct
  version: hf-v1
deploy:
  replicas: 1
  gpu_mem_util: 0.3
  image: local-pime/vllm-openai:v0.18.0
  role: prefill
`

// role 合法值解析 + 透传 create-deployment + audit。
func TestManifestRole(t *testing.T) {
	m, err := Parse([]byte(pdManifest))
	if err != nil {
		t.Fatal(err)
	}
	if m.Deploy.Role != "prefill" {
		t.Fatalf("role 解析错: %q", m.Deploy.Role)
	}
	ex := Executor{
		ModelExists:      func(name, version string) (bool, error) { return true, nil },
		CreateDeployment: func(raw []byte) error {
			if !strings.Contains(string(raw), `"role":"prefill"`) {
				t.Fatalf("create-deployment 未带 role: %s", raw)
			}
			return nil
		},
	}
	plan, err := m.Apply(ex)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.AuditMsg, "role=prefill") {
		t.Fatalf("audit 缺 role: %s", plan.AuditMsg)
	}
}

// role 非法值拒绝。
func TestManifestRoleInvalid(t *testing.T) {
	bad := strings.Replace(pdManifest, "role: prefill", "role: bogus", 1)
	if _, err := Parse([]byte(bad)); err == nil {
		t.Fatal("非法 role 应拒绝")
	}
}

// 空 role = 默认池（向后兼容：存量清单零变化）。
func TestManifestRoleEmpty(t *testing.T) {
	plain := strings.Replace(pdManifest, "\n  role: prefill", "", 1)
	m, err := Parse([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	if m.Deploy.Role != "" {
		t.Fatalf("无 role 应空: %q", m.Deploy.Role)
	}
}
