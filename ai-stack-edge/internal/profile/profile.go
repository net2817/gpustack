// Package profile 把探测到的卡型映射为引擎参数。
//
// 关键设计：卡型差异不只是显存，量化方式也不同——
// L4（Ada）支持 FP8，RTX 3090（Ampere）不支持，必须降到 INT8。
// 所以每张卡的 quantization 必须查表，不能用公式推。
package profile

import (
	"fmt"
	"regexp"

	"ai-stack/internal/config"
	"ai-stack/internal/detect"
)

// Match 匹配结果。
type Match struct {
	Profile  config.GPUProfile
	GPU      detect.GPU
	// Matched 为 false 表示未在表中找到，使用了保守默认值
	Matched bool
}

// Finder 卡型表查找器。
type Finder struct{ profiles *config.Profiles }

// New 创建查找器。
func New(p *config.Profiles) *Finder { return &Finder{profiles: p} }

// Find 为一张卡匹配 profile。
func (f *Finder) Find(g detect.GPU) Match {
	for _, p := range f.profiles.Profiles {
		if p.Match.Vendor != "" && p.Match.Vendor != g.Vendor {
			continue
		}
		if p.Match.ModelRegex == "" {
			continue
		}
		re, err := regexp.Compile(p.Match.ModelRegex)
		if err != nil {
			continue // 正则写错不应导致启动失败，跳过该条
		}
		if re.MatchString(g.Model) {
			return Match{Profile: p, GPU: g, Matched: true}
		}
	}
	return Match{Profile: conservativeProfile(g), GPU: g, Matched: false}
}

// conservativeProfile 未识别卡型时的保守配置。
func conservativeProfile(g detect.GPU) config.GPUProfile {
	vram := g.VramTotalMB / 1024
	if vram == 0 {
		vram = 16
	}
	return config.GPUProfile{
		VramGB:  vram,
		Engine:  config.EnginePref{Preferred: "vllm"},
		Defaults: config.EngineParams{
			Quantization:         "int8",
			GPUMemoryUtilization: 0.85,
			MaxModelLen:          16384,
		},
		Role: "edge", Notes: "未识别卡型，使用保守配置",
	}
}

// ModelSpec 模型的资源需求，来自模型包的 manifest.json。
type ModelSpec struct {
	Name         string
	Version      string
	MinVramGB    int
	Quantization string
	Engine       string
	MaxModelLen  int
}

// Plan 部署方案：卡型与模型都校验通过后的结果。
type Plan struct {
	Engine          string
	Args            []string
	Quantization    string
	MaxModelLen     int
	Notes           []string
}

// Resolve 校验模型与卡型兼容性，生成引擎启动参数。
//
// 返回 error 表示硬性不兼容（显存不够、引擎不支持），调用方必须拒绝部署。
// 可自动降级的情况（量化方式不匹配）不报错，记入 Notes。
func (m Match) Resolve(spec ModelSpec) (*Plan, error) {
	p := m.Profile

	// ① 显存硬校验
	if spec.MinVramGB > 0 && spec.MinVramGB > p.VramGB {
		return nil, fmt.Errorf("模型 %s 需要 %d GB 显存，当前卡型 %s 仅 %d GB，无法部署",
			spec.Name, spec.MinVramGB, m.GPU.Model, p.VramGB)
	}

	// ② 引擎选择
	engine := p.Engine.Preferred
	if spec.Engine != "" {
		engine = spec.Engine
	}
	if engine == "mindie" && !m.Matched {
		return nil, fmt.Errorf("昇腾卡型需 MindIE 引擎，但当前卡型表未配置该引擎")
	}

	// ③ 量化选择：模型要求与硬件能力取交集，不支持则降级
	quant := spec.Quantization
	notes := []string{}
	if quant == "fp8" && !p.Features.FP8 {
		quant = "int8"
		notes = append(notes, fmt.Sprintf("卡型 %s 不支持 FP8，已降级为 INT8", m.GPU.Model))
	}
	if quant == "" {
		quant = p.Defaults.Quantization
	}

	// ④ 上下文长度
	maxLen := spec.MaxModelLen
	if maxLen == 0 {
		maxLen = p.Defaults.MaxModelLen
	}
	if maxLen > p.Defaults.MaxModelLen && p.Defaults.MaxModelLen > 0 {
		notes = append(notes, fmt.Sprintf("上下文 %d 超出卡型建议上限 %d，已按上限截断",
			maxLen, p.Defaults.MaxModelLen))
		maxLen = p.Defaults.MaxModelLen
	}

	// ⑤ 未识别卡型提示
	if !m.Matched {
		notes = append(notes, "卡型未在能力表中登记，使用保守配置；建议补充 gpu_profiles.yaml")
	}

	args := BuildArgs(engine, spec.Name, quant, maxLen, p.Defaults.GPUMemoryUtilization)
	return &Plan{
		Engine: engine, Args: args, Quantization: quant,
		MaxModelLen: maxLen, Notes: notes,
	}, nil
}

// BuildArgs 生成引擎启动参数。不同引擎参数名不同，此处按引擎分支。
func BuildArgs(engine, modelPath, quant string, maxLen int, gpuMemUtil float64) []string {
	switch engine {
	case "sglang":
		return []string{
			"--model-path", modelPath,
			"--quantization", quant,
			"--context-length", fmt.Sprint(maxLen),
			"--mem-fraction-static", fmt.Sprintf("%.2f", gpuMemUtil),
		}
	case "mindie":
		return []string{
			"--model", modelPath,
			"--quant", quant,
			"--max-seq-len", fmt.Sprint(maxLen),
		}
	default: // vllm
		return []string{
			"--model", modelPath,
			"--quantization", quant,
			"--max-model-len", fmt.Sprint(maxLen),
			"--gpu-memory-utilization", fmt.Sprintf("%.2f", gpuMemUtil),
		}
	}
}
