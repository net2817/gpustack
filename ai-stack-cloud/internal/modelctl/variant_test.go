package modelctl

import (
	"strings"
	"testing"
)

// variant_test.go：F-O-01 验收——变体一等公民（注册命名约定 + 位宽分算联动）。

// 变体位宽映射：int8=8、awq=4、nvfp4=4；大小写不敏感；未登记拒绝。
func TestVariantBits(t *testing.T) {
	cases := map[string]int{"int8": 8, "INT8": 8, "int4": 4, "awq": 4, "gptq": 4, "fp8": 8, "nvfp4": 4, "NVFP4": 4}
	for name, want := range cases {
		if got := VariantBitsOf(name); got != want {
			t.Errorf("VariantBitsOf(%q) = %d, want %d", name, got, want)
		}
	}
	if err := ValidateVariant("int8"); err != nil {
		t.Errorf("int8 应合法: %v", err)
	}
	if err := ValidateVariant("unicorn"); err == nil {
		t.Error("未登记变体应拒绝")
	}
}

// 派生：主模型 7B bf16 → int8 变体（权重估算 = 7×1e9×8/8/1e6 = 7000MB）。
func TestDeriveVariant(t *testing.T) {
	base := Metadata{Name: "qwen7b", Version: "hf-v1", Source: "hf://org/qwen7b", Engine: "vllm", ParamsB: 7, CtxLen: 32768}
	dv, err := DeriveVariant(base, "int8")
	if err != nil {
		t.Fatal(err)
	}
	if dv.Name != "qwen7b" || dv.Version != "int8" {
		t.Fatalf("派生字段错: %+v", dv)
	}
	if dv.Bits != 8 {
		t.Fatalf("bits 应 8: %d", dv.Bits)
	}
	if dv.EstWeightsMB != 7000 {
		t.Fatalf("7B int8 权重应 7000MB: %d", dv.EstWeightsMB)
	}
	if dv.Source != base.Source || dv.Engine != "vllm" {
		t.Fatalf("source/engine 应沿用主模型: %+v", dv)
	}
	// int4 = 四分之一
	dv4, _ := DeriveVariant(base, "int4")
	if dv4.EstWeightsMB != 3500 {
		t.Fatalf("7B int4 权重应 3500MB: %d", dv4.EstWeightsMB)
	}
}

// 未登记变体派生拒绝。
func TestDeriveVariant_UnknownRejected(t *testing.T) {
	base := Metadata{Name: "m", Version: "v1", ParamsB: 7}
	if _, err := DeriveVariant(base, "quantum"); err == nil {
		t.Fatal("未登记变体应拒绝")
	}
	if !strings.Contains((func() string { _, e := DeriveVariant(base, "quantum"); return e.Error() })(), "未登记") {
		t.Error("错误信息应指明未登记")
	}
}

// 估算偏差联动：EstimateMB 对 int8/int4 变体的权重项差异 = 位宽比（≤15% 验收的机制面）。
// 这里只验权重分算比例（实测偏差需真机，属 N4 GPU 窗口项）。
func TestVariantEstimateScaling(t *testing.T) {
	base := Metadata{Name: "m", Version: "v1", ParamsB: 7}
	d8, _ := DeriveVariant(base, "int8")
	d4, _ := DeriveVariant(base, "int4")
	ratio := float64(d4.EstWeightsMB) / float64(d8.EstWeightsMB)
	if ratio < 0.49 || ratio > 0.51 {
		t.Fatalf("int4/int8 权重比应 0.5: %.3f", ratio)
	}
}
