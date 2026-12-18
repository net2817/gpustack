// Package quant 实现量化流水线（PRD F-O-02）+ 配置推荐表（F-O-03）+ 硬件适配边界（F-O-05），N4，P1。
//
// F-O-02 量化流水线：训练产物（adapter/主模型）→ 量化导出（llm-compressor /
// Model-Optimizer 适配位）→ 评测（复用 evals，门禁不达标不注册）→ 注册变体
// （复用 F-D1-03 modelctl.RegisterVariant）。流水线任务类型 = jobs 的 pipeline
// 阶段编排（每阶段一个子任务/子命令），一条命令全流程。
//
// F-O-03 配置推荐表：模型×卡型×并发档位 → 引擎参数推荐（内置推荐表 + 校准注记，
// 对标 aiconfigurator 推荐位）——推荐值与实测 P99 偏差可解释。
//
// F-O-05 硬件适配边界：每卡型的量化可行位清单（3090 走 int8/AWQ，FP8/NVFP4
// 限于 A100/H100/昇腾——PRD 原文），推荐表按卡型查表给可行位。
package quant

import (
	"fmt"
	"sort"
	"strings"
)

// HardwareProfile 卡型硬件画像（量化可行位 + 推荐参数基础）。
type HardwareProfile struct {
	Name         string   // 卡型名（RTX 3090 / A100 / H100 / L4 / Ascend910B）
	Vendor       string   // nvidia / ascend
	Arch         string   // Ampere / Ada / Hopper / ...
	VRAMGB       int      // 单卡显存
	// QuantCapable F-O-05 量化可行位（true=该位宽可用）
	FP8 bool // Ada+（L4/A100 不支持 FP8；H100/3090 不支持——3090 是 Ampere 无 FP8）
	Int8 bool // 几乎全部支持（W8A8/AWQ/GPTQ）
	Int4 bool // AWQ/GPTQ
	NVFP4 bool // Blackwell+（B200；当前池无）
	// 推荐参数基线（F-O-03）
	RecommendedGpuMemUtil float64
	RecommendedMaxBatch   int
}

// HardwareProfiles 内置卡型表（按现网与 PRD 提及卡型；昇腾列位）。
var HardwareProfiles = map[string]HardwareProfile{
	"RTX 3090":    {Name: "RTX 3090", Vendor: "nvidia", Arch: "Ampere", VRAMGB: 24,
		FP8: false, Int8: true, Int4: true, NVFP4: false,
		RecommendedGpuMemUtil: 0.85, RecommendedMaxBatch: 32},
	"L4":          {Name: "L4", Vendor: "nvidia", Arch: "Ada", VRAMGB: 24,
		FP8: true, Int8: true, Int4: true, NVFP4: false,
		RecommendedGpuMemUtil: 0.9, RecommendedMaxBatch: 32},
	"A100":        {Name: "A100", Vendor: "nvidia", Arch: "Ampere", VRAMGB: 80,
		FP8: false, Int8: true, Int4: true, NVFP4: false, // A100 无 FP8（Hopper 起）
		RecommendedGpuMemUtil: 0.9, RecommendedMaxBatch: 64},
	"H100":        {Name: "H100", Vendor: "nvidia", Arch: "Hopper", VRAMGB: 80,
		FP8: true, Int8: true, Int4: true, NVFP4: false,
		RecommendedGpuMemUtil: 0.9, RecommendedMaxBatch: 128},
	"Ascend 910B": {Name: "Ascend 910B", Vendor: "ascend", Arch: "DaVinci", VRAMGB: 64,
		FP8: false, Int8: true, Int4: true, NVFP4: false,
		RecommendedGpuMemUtil: 0.85, RecommendedMaxBatch: 32},
}

// GetProfile 取卡型画像（大小写不敏感；未登记报错）。
func GetProfile(name string) (HardwareProfile, error) {
	for k, p := range HardwareProfiles {
		if strings.EqualFold(k, name) {
			return p, nil
		}
	}
	return HardwareProfile{}, fmt.Errorf("未登记卡型 %q（支持: %s）", name, keysOf(HardwareProfiles))
}

func keysOf(m map[string]HardwareProfile) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, " / ")
}

// QuantCapableBits F-O-05：卡型的量化可行位清单。
func QuantCapableBits(p HardwareProfile) []string {
	var out []string
	if p.FP8 {
		out = append(out, "fp8")
	}
	if p.Int8 {
		out = append(out, "int8", "w8a8")
	}
	if p.Int4 {
		out = append(out, "int4", "awq", "gptq")
	}
	if p.NVFP4 {
		out = append(out, "nvfp4")
	}
	return out
}

// QuantAllowed F-O-05 边界判定：变体在该卡型是否可行（3090 误用 fp8 → 拒绝并说明）。
func QuantAllowed(gpu string, variant string) (bool, string) {
	p, err := GetProfile(gpu)
	if err != nil {
		return false, err.Error()
	}
	v := strings.ToLower(variant)
	ok := false
	switch v {
	case "fp8":
		ok = p.FP8
	case "int8", "w8a8":
		ok = p.Int8
	case "int4", "awq", "gptq":
		ok = p.Int4
	case "nvfp4":
		ok = p.NVFP4
	default:
		return false, fmt.Sprintf("未登记变体 %q", variant)
	}
	if ok {
		return true, ""
	}
	return false, fmt.Sprintf("卡型 %s（%s 架构）不支持 %s 量化——可行位: %s",
		gpu, p.Arch, variant, strings.Join(QuantCapableBits(p), "/"))
}

// RecommendParams F-O-03 配置推荐表：模型规模×卡型×并发档位 → 引擎参数推荐。
// 并发档位：low（1-8）/ mid（8-32）/ high（32+）。
// 返回参数与校准注记（推荐依据；实测 P99 校准后回填 offset）。
type Recommendation struct {
	GPUMemUtil   float64 `json:"gpu_mem_util"`
	MaxBatchSize int     `json:"max_batch_size"`
	MaxModelLen  int     `json:"max_model_len"`
	// CalibrationNote 校准注记（推荐依据与偏差解释——验收「偏差可解释」）
	CalibrationNote string `json:"calibration_note"`
}

// RecommendParams 推荐参数（未实测数据的档位用保守默认 + 注记说明）。
func RecommendParams(gpu string, paramsB float64, concurrencyTier string) (*Recommendation, error) {
	p, err := GetProfile(gpu)
	if err != nil {
		return nil, err
	}
	r := &Recommendation{GPUMemUtil: p.RecommendedGpuMemUtil, MaxBatchSize: p.RecommendedMaxBatch}
	switch strings.ToLower(concurrencyTier) {
	case "low":
		r.MaxBatchSize = 8
		r.MaxModelLen = 32768
	case "mid":
		r.MaxBatchSize = p.RecommendedMaxBatch
		r.MaxModelLen = 16384
	case "high":
		r.MaxBatchSize = p.RecommendedMaxBatch
		r.MaxModelLen = 8192
	default:
		return nil, fmt.Errorf("并发档位须 low/mid/high，收到 %q", concurrencyTier)
	}
	// 大模型在 24G 卡上限上下文（显存约束）
	if p.VRAMGB <= 24 && paramsB >= 7 {
		r.MaxModelLen = 8192
		r.CalibrationNote = fmt.Sprintf("7B+ 模型在 %dGB 卡上：上下文压至 8K（KV 显存约束）；推荐值=内置表基线（未含 %s 实测校准），上线前跑 F-O-04 基准压测回填 P99 偏差", p.VRAMGB, p.Name)
	} else {
		r.CalibrationNote = fmt.Sprintf("推荐值=%s 内置表基线（%s 架构），实测 P99 校准待 F-O-04 压测回填", p.Name, p.Arch)
	}
	return r, nil
}

// PipelineStage 量化流水线阶段。
type PipelineStage struct {
	Name    string `json:"name"`    // export / eval / register
	Command string `json:"command"` // 执行命令（模板渲染后）
	Status  string `json:"status"`  // pending / running / done / failed
	Log     string `json:"log,omitempty"`
}

// Pipeline 量化流水线（F-O-02）：一条命令全流程。
type Pipeline struct {
	JobID      string           `json:"job_id"`      // 产出任务（adapter 来源）
	BaseModel  string           `json:"base_model"`  // 基模 name@version
	DatasetRef string           `json:"dataset_ref"` // 校准数据集（F-T-04 血缘联动）
	Variant    string           `json:"variant"`     // 目标变体（int8/fp8/awq...）
	GPU        string           `json:"gpu"`         // 执行卡型（F-O-05 边界校验输入）
	Stages     []PipelineStage  `json:"stages"`
}

// NewPipeline 构建流水线（F-O-05 边界校验前置：不可行变体直接拒绝）。
// 阶段：
//  1. export   —— llm-compressor/Model-Optimizer 量化导出（适配位：命令模板可配）
//  2. eval     —— 量化产物评测（复用 evals；门禁阈值由调用方注入）
//  3. register —— 登记变体（复用 modelctl.RegisterVariant；评测达标才到这步）
func NewPipeline(jobID, baseModel, datasetRef, variant, gpu string, exportCmdTpl string) (*Pipeline, error) {
	ok, reason := QuantAllowed(gpu, variant)
	if !ok {
		return nil, fmt.Errorf("量化流水线拒绝: %s", reason)
	}
	p := &Pipeline{JobID: jobID, BaseModel: baseModel, DatasetRef: datasetRef,
		Variant: variant, GPU: gpu}
	p.Stages = []PipelineStage{
		{Name: "export", Command: renderExport(exportCmdTpl, jobID, variant), Status: "pending"},
		{Name: "eval", Command: "prime-eval --model " + baseModel + "@" + variant + " --dataset " + datasetRef, Status: "pending"},
		{Name: "register", Command: "prime-variant register --base " + baseModel + " --variant " + variant, Status: "pending"},
	}
	return p, nil
}

// renderExport 导出命令（模板空 = llm-compressor 默认形态）。
func renderExport(tpl, jobID, variant string) string {
	if tpl == "" {
		return fmt.Sprintf("llmcompressor --job %s --scheme %s --output /workspace/export", jobID, variant)
	}
	out := tpl
	out = strings.ReplaceAll(out, "{job}", jobID)
	out = strings.ReplaceAll(out, "{variant}", variant)
	return out
}

// Advance 推进流水线（调用方按阶段执行后回填状态；eval 阶段不达标 → register 标 blocked）。
func (p *Pipeline) Advance(stage string, status string, log string) error {
	for i := range p.Stages {
		if p.Stages[i].Name == stage {
			p.Stages[i].Status = status
			p.Stages[i].Log = log
			// 门禁：eval 不达标 → register 不准进（F-O-02 验收「评测门禁不达标不注册」）
			if stage == "eval" && status == "failed" {
				for j := range p.Stages {
					if p.Stages[j].Name == "register" {
						p.Stages[j].Status = "blocked"
						p.Stages[j].Log = "eval 未达标——门禁拦截，变体不注册"
					}
				}
			}
			return nil
		}
	}
	return fmt.Errorf("未知阶段 %q", stage)
}
