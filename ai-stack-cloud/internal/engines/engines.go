// Package engines 实现推理后端注册表（PRD v2.0 补充：GGUF 支持）。
//
// 背景：既有后端（vllm/sglang/trtllm/mindspore）只吃 safetensors 权重；
// GGUF 是 llama.cpp 的单文件量化格式。本包新增 llamacpp 后端
// （llama-server，OpenAI 兼容 API /v1/chat/completions），网关与计量无需改动。
//
// 每个后端登记：
//   - 容器镜像（官方或自建）
//   - 权重格式约束（GGUF vs safetensors；Import 时校验，防错格式进错引擎）
//   - serve 命令模板（docker 启动命令的引擎侧部分）
//   - 显存估算口径（权重=文件实测大小 + KV + 激活，×1.2 安全系数）
//   - 张量并行上限（llama.cpp 单 GPU，vLLM 可 tp 多卡）
package engines

import (
	"fmt"
	"strings"
)

// Format 权重格式。
const (
	FormatGGUF        = "gguf"        // llama.cpp 单文件量化权重
	FormatSafetensors = "safetensors" // vLLM/SGLang 标准格式
)

// Backend 一个推理后端。
type Backend struct {
	Name         string   `json:"name"`          // 引擎名（modelctl.Metadata.Engine / sched）
	Display      string   `json:"display"`       // 展示名
	Image        string   `json:"image"`         // 官方容器镜像
	Formats      []string `json:"formats"`       // 支持的权重格式
	OpenAICompat bool     `json:"openai_compat"` // 是否 OpenAI 兼容 API（网关直连前提）
	DefaultPort  int      `json:"default_port"`  // 容器内服务端口
	MaxTP        int      `json:"max_tp"`        // 张量并行上限（卡数上限）
	ActivationMB int64    `json:"activation_mb"` // 框架/激活开销（估算用）
	ReservePct   int      `json:"reserve_pct"`   // CUDA context 等预留
	Notes        string   `json:"notes,omitempty"`
}

// Registry 后端注册表（内置种子，可 Register 扩展）。
type Registry struct {
	byName map[string]*Backend
	order  []string
}

// Default 内置注册表：vllm / sglang / llamacpp。
func Default() *Registry {
	r := &Registry{byName: map[string]*Backend{}}
	for _, b := range []*Backend{
		{
			Name: "vllm", Display: "vLLM", Image: "vllm/vllm-openai:latest",
			Formats: []string{FormatSafetensors}, OpenAICompat: true,
			DefaultPort: 8000, MaxTP: 8, ActivationMB: 1536, ReservePct: 3,
			Notes: "主力后端；FP8/TP/前缀缓存（PRD C02 口径）",
		},
		{
			Name: "sglang", Display: "SGLang", Image: "lmsysorg/sglang:latest",
			Formats: []string{FormatSafetensors}, OpenAICompat: true,
			DefaultPort: 8000, MaxTP: 8, ActivationMB: 1280, ReservePct: 3,
			Notes: "RadixAttention 前缀复用",
		},
		{
			Name: "llamacpp", Display: "llama.cpp (GGUF)", Image: "ghcr.io/ggml-org/llama.cpp:server",
			Formats: []string{FormatGGUF}, OpenAICompat: true,
			DefaultPort: 8000, MaxTP: 1, ActivationMB: 256, ReservePct: 5,
			Notes: "GGUF 单文件量化权重（Q4_K_M 等）；llama-server OpenAI 兼容；单 GPU（-ngl 全层 offload）；消费级卡友好",
		},
	} {
		r.Register(b)
	}
	return r
}

// Register 注册/覆盖后端。
func (r *Registry) Register(b *Backend) {
	if _, ok := r.byName[b.Name]; !ok {
		r.order = append(r.order, b.Name)
	}
	r.byName[b.Name] = b
}

// Get 查后端（未知返回 false）。
func (r *Registry) Get(name string) (*Backend, bool) {
	b, ok := r.byName[strings.ToLower(name)]
	return b, ok
}

// List 全量（注册顺序）。
func (r *Registry) List() []*Backend {
	out := make([]*Backend, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.byName[n])
	}
	return out
}

// ValidateSource Import 校验：引擎与权重格式必须匹配（来源 URL 或路径里的格式线索）。
// file:// 直接看扩展名；hf://ms://s3:// 看路径是否含 .gguf（GGUF 仓一般整仓都是，
// 如 Qwen/Qwen2.5-7B-Instruct-GGUF）；无法判定时放行（真格式以拉取后落盘为准）。
func (r *Registry) ValidateSource(engine, source string) error {
	b, ok := r.Get(engine)
	if !ok {
		return fmt.Errorf("未知推理后端 %q（已注册：%s）", engine, strings.Join(r.order, "/"))
	}
	if len(b.Formats) == 0 {
		return nil
	}
	src := strings.ToLower(source)
	isGGUF := strings.Contains(src, ".gguf") || strings.Contains(src, "-gguf")
	switch {
	case containsFormat(b.Formats, FormatGGUF):
		return nil // llamacpp 也吃 safetensors 转换产物，不硬卡
	default:
		if isGGUF {
			return fmt.Errorf("后端 %s 不支持 GGUF 权重（检测到 gguf 线索）；请换 llamacpp 后端，或使用 safetensors 原始权重", b.Display)
		}
	}
	return nil
}

func containsFormat(fs []string, f string) bool {
	for _, x := range fs {
		if x == f {
			return true
		}
	}
	return false
}

// EstimateVRAMMB 后端侧显存估算（MB）。
// weightMB 由调用方给（GGUF=文件实测大小；safetensors=参数量×位宽/8 换算）；
// ctxTokens 乘 KV 系数（llama.cpp 按 f16 KV cache 2×layers×hidden，未登记结构时
// 用经验值：每 1k 上下文 ≈ 权重的 0.6%——保守近似，标注 estimated）。
func (b *Backend) EstimateVRAMMB(weightMB, ctxTokens int64) (total int64, breakdown string) {
	kv := weightMB * ctxTokens / 1000 * 6 / 1000 // 每 1k ctx ≈ 权重 0.6%
	if kv < 64 {
		kv = 64 // KV 最小 64MB 防估成 0
	}
	base := weightMB + kv + b.ActivationMB
	total = (base + base*int64(b.ReservePct)/100) * 12 / 10
	return total, fmt.Sprintf("权重 %dMB + KV %dMB + 激活 %dMB，×1.2 = %dMB", weightMB, kv, b.ActivationMB, total)
}

// ServeArgs llama-server 启动参数（容器内；docker 侧端口映射由 Launcher 管）。
// modelPath 容器内 GGUF 路径；ctx 上下文；ngl GPU offload 层数（99=全 offload）。
func (b *Backend) ServeArgs(modelPath string, port, ctx int) []string {
	if port <= 0 {
		port = b.DefaultPort
	}
	if ctx <= 0 {
		ctx = 8192
	}
	if b.Name == "llamacpp" {
		return []string{
			"llama-server",
			"-m", modelPath,
			"--host", "0.0.0.0",
			"--port", fmt.Sprint(port),
			"-c", fmt.Sprint(ctx),
			"-ngl", "99",
		}
	}
	// vLLM 形态（参考实现；生产 serving 走院端 E 系列/云端部署，不在本包展开）
	return []string{"python", "-m", "vllm.entrypoints.openai.api_server",
		"--model", modelPath, "--host", "0.0.0.0", "--port", fmt.Sprint(port)}
}
