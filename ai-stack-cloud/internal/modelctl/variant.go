// variant.go：模型量化变体管理（PRD F-O-01，N2 P0）。
//
// 变体作为模型制品一等公民的落地语义：
//   - 命名约定：变体 = 主模型的特殊 version——`<model>@<variant>`，variant 取
//     量化位宽标准化名（int8 / int4 / awq / fp8 / fp4，大小写不敏感）；bf16 主
//     版本不变（hf-v1 等）。
//   - 位宽映射：variant → Bits（显存估算输入，sched.EstimateMB 按 Bits 分算
//     权重显存——int8=bf16 一半、int4=四分之一，验收口径「估算与实测偏差 ≤15%」
//     的机制基础）。
//   - DeriveVariant：从主模型派生变体元数据（同 source 引擎、bits 换算、显存
//     预估），导入由调用方走 Repo.Import（name@variant 注册即一等公民）。
//   - 路由：部署名即路由名（deployment.Spec.Name），变体部署 `model@int8` 自带
//     独立路由——变体间互不串扰、下线不影响主版本（复用既有机制，无需新代码）。
package modelctl

import (
	"fmt"
	"strings"
)

// VariantBits 量化变体 → 位宽（估算输入；unknown 返回 0=调用方拒绝）。
var VariantBits = map[string]int{
	"int8": 8, "int4": 4, "awq": 4, "gptq": 4,
	"fp8": 8, "fp4": 4, "nvfp4": 4,
}

// NormalizeVariant 变体名标准化（小写；awq/gptq 保留原名）。
func NormalizeVariant(v string) string {
	return strings.ToLower(strings.TrimSpace(v))
}

// VariantBitsOf 变体位宽（0 = 未登记变体名）。
func VariantBitsOf(variant string) int {
	return VariantBits[NormalizeVariant(variant)]
}

// ValidateVariant 变体名合法性（登记表内才算变体；自由 version 不受此限）。
func ValidateVariant(variant string) error {
	if VariantBitsOf(variant) == 0 {
		return fmt.Errorf("未登记的变体名 %q（支持: int8/int4/awq/gptq/fp8/fp4/nvfp4）", variant)
	}
	return nil
}

// DerivedVariant 从主模型派生的变体导入元数据。
type DerivedVariant struct {
	Name    string  `json:"name"`              // 主模型名
	Version string  `json:"version"`           // 变体名（int8 等）
	Source  string  `json:"source"`            // 沿用主模型 source（量化产物发布到同源）
	Engine  string  `json:"engine"`            // 同主模型
	Bits    int     `json:"bits"`              // 变体位宽（估算与调度输入）
	CtxLen  int     `json:"ctx_len,omitempty"` // 同主模型
	// EstWeightsMB 估算权重显存（主模型 ParamsB × Bits/8；调度分算用同公式）
	EstWeightsMB int64 `json:"est_weights_mb"`
}

// DeriveVariant 派生变体元数据（base 主模型元数据 + 变体名）。
// 主模型缺 ParamsB 时显存预估退化 0（导入不受阻，调度按模型登记值分算）。
func DeriveVariant(base Metadata, variant string) (*DerivedVariant, error) {
	variant = NormalizeVariant(variant)
	bits := VariantBitsOf(variant)
	if bits == 0 {
		return nil, fmt.Errorf("未登记的变体名 %q（支持: int8/int4/awq/gptq/fp8/fp4/nvfp4）", variant)
	}
	dv := &DerivedVariant{
		Name: base.Name, Version: variant,
		Source: base.Source, Engine: base.Engine,
		Bits: bits, CtxLen: base.CtxLen,
	}
	if base.ParamsB > 0 {
		dv.EstWeightsMB = int64(base.ParamsB * 1e9 * float64(bits) / 8 / 1e6)
	}
	return dv, nil
}
