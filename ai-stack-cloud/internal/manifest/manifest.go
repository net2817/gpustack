// Package manifest 实现部署清单（Deployment Manifest，PRD F-D1-02，N1 P0）。
//
// 一个 YAML 声明完整的推理服务：模型来源 × 引擎与参数 × 资源 × 副本 × 路由策略。
// 提交 → （模型缺失时导入）→ 创建 Deployment → 路由自动挂载——全程无人工 docker run，
// 清单文本进审计（diff 可审计 = YAML 原文随审计行入库）。
//
// 清单形（对齐 deployment.Spec + modelctl.Metadata 已有字段，不引入平行概念）：
//
//	apiVersion: prime/v1
//	kind: ModelDeployment
//	metadata:
//	  name: med-qwen            # 部署名 = 网关路由名
//	  project: hospital-a
//	model:
//	  name: qwen2.5-0.5b-instruct
//	  version: hf-v1
//	  source: hf://Qwen/Qwen2.5-0.5B-Instruct   # 缺失时导入；已有模型可省略 source
//	  engine: vllm
//	  ctx_len: 32768
//	deploy:
//	  replicas: 1
//	  gpus_per_replica: 1
//	  gpu_mem_util: 0.9
//	  image: local-pime/vllm-openai:v0.18.0     # 可选覆盖
//	  extra_args: ["--enable-lora"]
//	  max_restarts: 3
//
// 编排为三步计划（Parse → Plan → 由 server deps 执行），本包只做解析/校验/计划，
// 不直接依赖 modelctl/deployment（依赖倒置：执行函数由调用方注入）。
package manifest

import (
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// Manifest 部署清单。
type Manifest struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name    string `yaml:"name"`
		Project string `yaml:"project"`
	} `yaml:"metadata"`
	Model struct {
		Name      string `yaml:"name"`
		Version   string `yaml:"version"`
		Source    string `yaml:"source,omitempty"`
		Engine    string `yaml:"engine,omitempty"`
		CtxLen    int    `yaml:"ctx_len,omitempty"`
		Bits      int    `yaml:"bits,omitempty"`
		VerifyKey string `yaml:"verify_key,omitempty"` // F-D1-01 联动：验签公钥路径（空=不验签）
	} `yaml:"model"`
	Deploy struct {
		Replicas       int      `yaml:"replicas"`
		GPUsPerReplica int      `yaml:"gpus_per_replica,omitempty"`
		GpuMemUtil     float64  `yaml:"gpu_mem_util,omitempty"`
		Image          string   `yaml:"image,omitempty"`
		ExtraArgs      []string `yaml:"extra_args,omitempty"`
		MaxRestarts   int      `yaml:"max_restarts,omitempty"`
		StartTimeoutS int      `yaml:"start_timeout_s,omitempty"` // 启动健康检查窗口秒（慢节点/大模型冷启动调大）
		Labels         map[string]string `yaml:"labels,omitempty"`
		// Role P/D 分离角色（F-I-03）：空=默认池 / prefill / decode。
		// 清单声明角色 → Deployment 名即角色池成员（路由 targets 经 SetRouteTargets
		// 带 role 下发，网关按 X-PIME-Role 池过滤）。验证口径（v5.2.3）：
		// 单卡 3090 亦可演示（prefill/decode 两清单同卡部署，池语义正确性成立；
		// 性能收益需 2 卡）。
		Role string `yaml:"role,omitempty"`
	} `yaml:"deploy"`
	// Autoscale 内联扩缩容策略（可选；结构与 deployment.AutoscalePolicy 对齐）
	Autoscale *struct {
		Enabled         bool `yaml:"enabled"`
		MinReplicas     int  `yaml:"min_replicas"`
		MaxReplicas     int  `yaml:"max_replicas"`
		ScaleDownAfterS int  `yaml:"scale_down_after_s"`
		CooldownS       int  `yaml:"cooldown_s"`
	} `yaml:"autoscale,omitempty"`

	autoscaleRaw []byte // Autoscale 段原始字节（透传给 SetAutoscale，解析归 deployment 包）
}

// Parse 解析并校验清单（apiVersion/kind/名称规范/资源边界）。
func Parse(raw []byte) (*Manifest, error) {
	var m Manifest
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("清单 YAML 解析失败: %w", err)
	}
	if m.APIVersion != "prime/v1" {
		return nil, fmt.Errorf("apiVersion 必须 prime/v1，收到 %q", m.APIVersion)
	}
	if m.Kind != "ModelDeployment" {
		return nil, fmt.Errorf("kind 必须 ModelDeployment，收到 %q", m.Kind)
	}
	if m.Metadata.Name == "" || m.Model.Name == "" || m.Model.Version == "" {
		return nil, fmt.Errorf("metadata.name 与 model.name/version 必填")
	}
	for i, r := range m.Metadata.Name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
		if !ok || (i == 0 && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')) {
			return nil, fmt.Errorf("metadata.name 只能由小写字母/数字/-/_/. 组成且首字符为字母或数字: %q", m.Metadata.Name)
		}
	}
	if m.Deploy.Replicas < 0 || m.Deploy.Replicas > 64 {
		return nil, fmt.Errorf("deploy.replicas 须在 0-64")
	}
	if m.Model.Source != "" && !strings.Contains(m.Model.Source, "://") {
		return nil, fmt.Errorf("model.source 必须带 scheme（hf:// ms:// s3:// file://），收到 %q", m.Model.Source)
	}
	if r := strings.ToLower(strings.TrimSpace(m.Deploy.Role)); r != "" && r != "prefill" && r != "decode" {
		return nil, fmt.Errorf("deploy.role 只支持 prefill/decode（空=默认池），收到 %q", m.Deploy.Role)
	}
	// autoscale 段原始字节透传（结构校验归 deployment.SetAutoscale 语义）
	if idx := indexAutoscale(raw); idx >= 0 {
		m.autoscaleRaw = extractYAMLBlock(raw, idx)
	}
	return &m, nil
}

// indexAutoscale 顶层 autoscale: 行位置（避免 yaml 库 capture 原文的复杂度）。
func indexAutoscale(raw []byte) int {
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "autoscale:") {
			return i
		}
	}
	return -1
}

// extractYAMLBlock 从 autoscale: 行开始取缩进块（简单版：取到下一个同行级键或 EOF）。
func extractYAMLBlock(raw []byte, startLine int) []byte {
	lines := strings.Split(string(raw), "\n")
	var out []string
	out = append(out, lines[startLine])
	for i := startLine + 1; i < len(lines); i++ {
		l := lines[i]
		if l == "" {
			out = append(out, l)
			continue
		}
		if !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "\t") {
			break // 下一个顶层键
		}
		out = append(out, l)
	}
	return []byte(strings.Join(out, "\n"))
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// Executor 编排执行接口（server 装配注入；返回值对齐 deps 面）。
type Executor struct {
	// ModelExists 模型 name@version 是否已存在
	ModelExists func(name, version string) (bool, error)
	// ImportModel 导入模型（raw = modelctl.Metadata JSON）
	ImportModel func(raw []byte) error
	// CreateDeployment 创建部署（raw = deployment.Spec JSON）
	CreateDeployment func(raw []byte) error
	// Autoscale 可选：写入扩缩容策略（nil = 清单不带 autoscale）
	SetAutoscale func(deployment string, raw []byte) error
}

// Plan 编排计划（执行顺序即切片序；audit 描述随计划返回）。
type Plan struct {
	Steps    []string // "import-model" / "create-deployment" / "set-autoscale"
	AuditMsg string
}

// BuildPlan 依据清单与模型现状生成执行计划。
// 模型已存在 → 跳过导入（幂等重提交语义）；清单 diff 审计 = AuditMsg 携带清单关键域。
func (m *Manifest) BuildPlan(ex Executor) (*Plan, error) {
	p := &Plan{}
	exists, err := ex.ModelExists(m.Model.Name, m.Model.Version)
	if err != nil {
		return nil, fmt.Errorf("查询模型: %w", err)
	}
	if !exists {
		if m.Model.Source == "" {
			return nil, fmt.Errorf("模型 %s@%s 不存在且清单未声明 model.source（无法导入）", m.Model.Name, m.Model.Version)
		}
		p.Steps = append(p.Steps, "import-model")
	}
	p.Steps = append(p.Steps, "create-deployment")
	if m.needsAutoscale() {
		p.Steps = append(p.Steps, "set-autoscale")
	}
	p.AuditMsg = fmt.Sprintf("manifest.apply name=%s model=%s@%s engine=%s replicas=%d source=%s role=%s",
		m.Metadata.Name, m.Model.Name, m.Model.Version, m.Model.Engine, m.Deploy.Replicas, m.Model.Source, m.Deploy.Role)
	return p, nil
}

// needsAutoscale 清单内联 autoscale 段检测（Deploy.Labels 复用不了；独立顶层段见 Apply）
func (m *Manifest) needsAutoscale() bool { return m.autoscaleRaw != nil }

// Apply 执行编排计划（幂等：模型已存在跳过导入；部署已存在报错由 CreateDeployment 语义决定）。
// importRaw/createRaw 由本包组装（调用方无需了解两套 spec）。
func (m *Manifest) Apply(ex Executor) (*Plan, error) {
	plan, err := m.BuildPlan(ex)
	if err != nil {
		return nil, err
	}
	for _, step := range plan.Steps {
		switch step {
		case "import-model":
			meta := map[string]any{
				"name": m.Model.Name, "version": m.Model.Version, "source": m.Model.Source,
			}
			if m.Model.Engine != "" {
				meta["engine"] = m.Model.Engine
			}
			if m.Model.CtxLen > 0 {
				meta["ctx_len"] = m.Model.CtxLen
			}
			if m.Model.Bits > 0 {
				meta["bits"] = m.Model.Bits
			}
			raw, _ := jsonMarshal(meta)
			if err := ex.ImportModel(raw); err != nil {
				return plan, fmt.Errorf("step import-model: %w", err)
			}
		case "create-deployment":
			dep := map[string]any{
				"name": m.Metadata.Name, "model": m.Model.Name, "version": m.Model.Version,
				"replicas": m.Deploy.Replicas,
			}
			if m.Model.Engine != "" {
				dep["engine"] = m.Model.Engine
			}
			if m.Deploy.GPUsPerReplica > 0 {
				dep["gpus_per_replica"] = m.Deploy.GPUsPerReplica
			}
			if m.Deploy.GpuMemUtil > 0 {
				dep["gpu_mem_util"] = m.Deploy.GpuMemUtil
			}
			if m.Deploy.Image != "" {
				dep["image"] = m.Deploy.Image
			}
			if len(m.Deploy.ExtraArgs) > 0 {
				dep["extra_args"] = m.Deploy.ExtraArgs
			}
			if m.Deploy.MaxRestarts > 0 {
				dep["max_restarts"] = m.Deploy.MaxRestarts
			}
			if m.Deploy.StartTimeoutS > 0 {
				dep["start_timeout_s"] = m.Deploy.StartTimeoutS
			}
			if len(m.Deploy.Labels) > 0 {
				dep["labels"] = m.Deploy.Labels
			}
			if r := strings.ToLower(strings.TrimSpace(m.Deploy.Role)); r != "" {
				dep["role"] = r
			}
			raw, _ := jsonMarshal(dep)
			if err := ex.CreateDeployment(raw); err != nil {
				return plan, fmt.Errorf("step create-deployment: %w", err)
			}
		case "set-autoscale":
			if ex.SetAutoscale != nil && m.autoscaleRaw != nil {
				if err := ex.SetAutoscale(m.Metadata.Name, m.autoscaleRaw); err != nil {
					return plan, fmt.Errorf("step set-autoscale: %w", err)
				}
			}
		}
	}
	return plan, nil
}
