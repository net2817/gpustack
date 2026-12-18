package profile

import (
	"testing"

	"ai-stack/internal/config"
	"ai-stack/internal/detect"
)

// 用真实示例配置验证卡型矩阵，确保示例表本身可用
func TestMatrix_WithExampleConfig(t *testing.T) {
	profs, err := config.LoadProfiles("../../configs/gpu_profiles.yaml")
	if err != nil {
		t.Skipf("示例配置不可用: %v", err)
	}
	f := New(profs)

	cases := []struct {
		vendor, model string
		wantMatched   bool
		wantRole      string
		wantQuant     string
	}{
		{"nvidia", "NVIDIA H100 80GB HBM3", true, "cloud", "fp8"},
		{"nvidia", "NVIDIA A100-SXM4-80GB", true, "cloud", "int8"},
		{"nvidia", "NVIDIA L4", true, "edge", "fp8"},
		{"nvidia", "NVIDIA GeForce RTX 3090", true, "edge", "int8"},
		{"nvidia", "NVIDIA L40S", true, "edge", "fp8"},
		{"ascend", "Ascend 910B", true, "edge", "int8"},
		{"nvidia", "NVIDIA RTX A4000", false, "edge", "int8"}, // 未登记
	}

	for _, c := range cases {
		g := detect.GPU{Vendor: c.vendor, Model: c.model, VramTotalMB: 24576}
		m := f.Find(g)
		if m.Matched != c.wantMatched {
			t.Errorf("%s: matched=%v, want %v", c.model, m.Matched, c.wantMatched)
		}
		if m.Profile.Role != c.wantRole {
			t.Errorf("%s: role=%q, want %q", c.model, m.Profile.Role, c.wantRole)
		}
		if m.Profile.Defaults.Quantization != c.wantQuant {
			t.Errorf("%s: quant=%q, want %q", c.model, m.Profile.Defaults.Quantization, c.wantQuant)
		}
	}
}

// 关键：L4 与 3090 显存相同但量化方式必须不同
func TestMatrix_L4vs3090_DifferentQuant(t *testing.T) {
	profs, _ := config.LoadProfiles("../../configs/gpu_profiles.yaml")
	f := New(profs)

	l4 := f.Find(detect.GPU{Vendor: "nvidia", Model: "NVIDIA L4", VramTotalMB: 24576})
	c3090 := f.Find(detect.GPU{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 3090", VramTotalMB: 24576})

	if l4.Profile.VramGB != c3090.Profile.VramGB {
		t.Fatalf("两者应同为 24GB，实际 %d vs %d", l4.Profile.VramGB, c3090.Profile.VramGB)
	}
	if l4.Profile.Defaults.Quantization == c3090.Profile.Defaults.Quantization {
		t.Errorf("显存相同但量化方式必须不同（L4 支持 FP8，3090 不支持），实际都是 %s",
			l4.Profile.Defaults.Quantization)
	}
}
