package engines

// engines_test.go：注册表 / 格式校验 / 显存估算 / serve 参数。

import (
	"strings"
	"testing"
)

func TestDefaultRegistry(t *testing.T) {
	r := Default()
	if got := len(r.List()); got != 3 {
		t.Fatalf("内置后端数 %d ≠ 3", got)
	}
	lc, ok := r.Get("llamacpp")
	if !ok {
		t.Fatal("查不到 llamacpp")
	}
	if !lc.OpenAICompat || lc.MaxTP != 1 || !strings.Contains(lc.Image, "ggml-org/llama.cpp") {
		t.Errorf("llamacpp 条目不符: %+v", lc)
	}
	if !containsFormat(lc.Formats, FormatGGUF) {
		t.Errorf("llamacpp 应支持 gguf")
	}
	// 大小写不敏感
	if _, ok := r.Get("LlamaCpp"); !ok {
		t.Error("Get 应大小写不敏感")
	}
}

func TestValidateSource(t *testing.T) {
	r := Default()
	// vllm + GGUF 来源 → 拒绝
	if err := r.ValidateSource("vllm", "hf://Qwen/Qwen2.5-7B-Instruct-GGUF"); err == nil || !strings.Contains(err.Error(), "GGUF") {
		t.Errorf("vllm+GGUF 应拒绝: %v", err)
	}
	if err := r.ValidateSource("vllm", "file:///models/qwen.gguf"); err == nil {
		t.Errorf(".gguf 文件应拒绝")
	}
	// llamacpp + GGUF → 放行
	if err := r.ValidateSource("llamacpp", "hf://Qwen/Qwen2.5-7B-Instruct-GGUF"); err != nil {
		t.Errorf("llamacpp+GGUF 应放行: %v", err)
	}
	if err := r.ValidateSource("llamacpp", "file:///models/qwen-q4_k_m.gguf"); err != nil {
		t.Errorf(".gguf 文件应放行: %v", err)
	}
	// vllm + safetensors → 放行
	if err := r.ValidateSource("vllm", "hf://Qwen/Qwen2.5-7B-Instruct"); err != nil {
		t.Errorf("vllm+官方仓应放行: %v", err)
	}
	// 未知引擎
	if err := r.ValidateSource("tensorrt", "file:///x"); err == nil || !strings.Contains(err.Error(), "未知推理后端") {
		t.Errorf("未知引擎应报错并列已注册项: %v", err)
	}
	// 扩展注册
	r.Register(&Backend{Name: "trtllm", Formats: []string{FormatSafetensors}, Display: "TRT-LLM"})
	if err := r.ValidateSource("trtllm", "hf://x/y-GGUF"); err == nil {
		t.Error("新注册后端同样受格式校验")
	}
}

func TestEstimateVRAM(t *testing.T) {
	r := Default()
	lc, _ := r.Get("llamacpp")
	// Qwen2.5-7B Q4_K_M GGUF ≈ 4.7GB = 4813MB，8k 上下文
	total, br := lc.EstimateVRAMMB(4813, 8192)
	// KV = 4813×8192/1000×6/1000 ≈ 236MB；base=4813+236+256=5305；×1.05×1.2 ≈ 6684
	if total < 6300 || total > 7000 {
		t.Errorf("7B Q4 GGUF 8k 估算应 ~6.5GB，得到 %dMB", total)
	}
	if !strings.Contains(br, "权重 4813MB") || !strings.Contains(br, "×1.2") {
		t.Errorf("breakdown=%s", br)
	}
	// 小模型 KV 下限
	total2, _ := lc.EstimateVRAMMB(100, 512)
	if total2 <= 100 {
		t.Errorf("估算应含 KV 下限与开销")
	}
}

func TestServeArgs(t *testing.T) {
	r := Default()
	lc, _ := r.Get("llamacpp")
	args := lc.ServeArgs("/models/qwen.gguf", 0, 0)
	joined := strings.Join(args, " ")
	for _, want := range []string{"llama-server", "-m /models/qwen.gguf", "--host 0.0.0.0", "--port 8000", "-c 8192", "-ngl 99"} {
		if !strings.Contains(joined, want) {
			t.Errorf("llama-server 参数缺 %q: %s", want, joined)
		}
	}
	// 显式端口/上下文
	args2 := lc.ServeArgs("/m.gguf", 9000, 16384)
	if !strings.Contains(strings.Join(args2, " "), "--port 9000") || !strings.Contains(strings.Join(args2, " "), "-c 16384") {
		t.Errorf("显式参数未生效: %v", args2)
	}
}
