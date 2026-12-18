package profile

import (
	"testing"

	"ai-stack/internal/config"
	"ai-stack/internal/detect"
)

func testProfiles() *config.Profiles {
	return &config.Profiles{Profiles: []config.GPUProfile{
		{Match: config.ProfileMatch{Vendor: "nvidia", ModelRegex: "L4"}, VramGB: 24,
			Features: config.Features{FP8: true}, Engine: config.EnginePref{Preferred: "vllm"},
			Defaults: config.EngineParams{Quantization: "fp8", GPUMemoryUtilization: 0.90, MaxModelLen: 32768, MaxModelSizeB: 14},
			Role: "edge", Verified: false},
		{Match: config.ProfileMatch{Vendor: "nvidia", ModelRegex: "RTX 3090"}, VramGB: 24,
			Features: config.Features{FP8: false}, Engine: config.EnginePref{Preferred: "vllm"},
			Defaults: config.EngineParams{Quantization: "int8", GPUMemoryUtilization: 0.92, MaxModelLen: 16384},
			Role: "edge", Verified: false},
	}}
}

// 显存不足必须硬性拒绝，不能带病启动
func TestResolve_VramTooSmall(t *testing.T) {
	f := New(testProfiles())
	m := f.Find(detect.GPU{Vendor: "nvidia", Model: "NVIDIA L4", VramTotalMB: 24576})

	_, err := m.Resolve(ModelSpec{Name: "big", MinVramGB: 40, Quantization: "fp8"})
	if err == nil {
		t.Fatal("显存不足应当报错，实际返回 nil")
	}
	want := "需要 40 GB 显存"
	if !contains(err.Error(), want) {
		t.Errorf("错误信息应包含 %q，实际: %v", want, err)
	}
}

// L4 支持 FP8，应保持 FP8 不降级
func TestResolve_FP8KeptOnL4(t *testing.T) {
	f := New(testProfiles())
	m := f.Find(detect.GPU{Vendor: "nvidia", Model: "NVIDIA L4", VramTotalMB: 24576})

	p, err := m.Resolve(ModelSpec{Name: "m", MinVramGB: 10, Quantization: "fp8", MaxModelLen: 16384})
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if p.Quantization != "fp8" {
		t.Errorf("L4 应保持 fp8，实际 %s", p.Quantization)
	}
	if len(p.Notes) != 0 {
		t.Errorf("不应有降级提示，实际: %v", p.Notes)
	}
}

// RTX 3090 不支持 FP8，必须自动降级为 INT8 并记录提示
func TestResolve_FP8DowngradeOn3090(t *testing.T) {
	f := New(testProfiles())
	m := f.Find(detect.GPU{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 3090", VramTotalMB: 24576})

	p, err := m.Resolve(ModelSpec{Name: "m", MinVramGB: 10, Quantization: "fp8", MaxModelLen: 16384})
	if err != nil {
		t.Fatalf("不应报错（应降级而非拒绝）: %v", err)
	}
	if p.Quantization != "int8" {
		t.Errorf("3090 应降级为 int8，实际 %s", p.Quantization)
	}
	if len(p.Notes) == 0 || !contains(p.Notes[0], "不支持 FP8") {
		t.Errorf("应记录降级提示，实际: %v", p.Notes)
	}
}

// 上下文超限应截断并提示，而不是直接拒绝
func TestResolve_ContextClamped(t *testing.T) {
	f := New(testProfiles())
	m := f.Find(detect.GPU{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 3090", VramTotalMB: 24576})

	p, err := m.Resolve(ModelSpec{Name: "m", MinVramGB: 10, Quantization: "int8", MaxModelLen: 65536})
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	if p.MaxModelLen != 16384 {
		t.Errorf("应截断到 16384，实际 %d", p.MaxModelLen)
	}
	if len(p.Notes) == 0 {
		t.Error("应记录截断提示")
	}
}

// 未登记卡型应使用保守配置，且标记未匹配
func TestFind_UnknownFallsBack(t *testing.T) {
	f := New(testProfiles())
	m := f.Find(detect.GPU{Vendor: "nvidia", Model: "NVIDIA RTX A4000", VramTotalMB: 16384})

	if m.Matched {
		t.Error("未登记卡型不应标记为已匹配")
	}
	if m.Profile.Defaults.Quantization != "int8" {
		t.Errorf("保守配置应使用 int8，实际 %s", m.Profile.Defaults.Quantization)
	}
	if m.Profile.VramGB != 16 {
		t.Errorf("应从探测值推算 16GB，实际 %d", m.Profile.VramGB)
	}
}

// 昇腾卡型必须用 MindIE，若表里没配该引擎应明确报错
func TestResolve_AscendNeedsMindIE(t *testing.T) {
	f := New(testProfiles())
	m := f.Find(detect.GPU{Vendor: "ascend", Model: "Ascend 910B", VramTotalMB: 65536})

	_, err := m.Resolve(ModelSpec{Name: "m", MinVramGB: 10, Engine: "mindie"})
	if err == nil {
		t.Fatal("昇腾引擎未配置时应报错")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
