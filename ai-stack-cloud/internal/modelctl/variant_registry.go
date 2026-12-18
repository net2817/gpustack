package modelctl

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// F-D1-03 变体路由：变体版本登记与查询。
// 设计：变体 = modelctl 里一个独立的 model@version 记录（version = 变体名 int8/int4/awq/fp8/gptq），
// 部署名（= 网关路由名）天然按变体隔离（qwen-fp8 / qwen-int4 互不串扰，复用 C08 model 改写）；
// 调度按变体 Bits 分算显存（DeriveVariant 公式）；变体下线 = 删部署，主版本部署不受影响。
// 判定：同一 model 下 version ∈ 变体名集合 且 Bits ≠ 主版本 Bits。

// RegisterVariant 把主模型 base@baseVer 的量化变体登记为独立版本 variant。
// 幂等：已存在且位宽/引擎一致 → 直接返回；不一致 → 报错。
func (r *Repo) RegisterVariant(base, baseVer, variant string) (*Metadata, error) {
	v := NormalizeVariant(variant)
	if v == "" || v == "none" {
		return nil, fmt.Errorf("变体名非法: %q（none/空 = 主版本本身）", variant)
	}
	base_, err := r.Get(base, baseVer)
	if err != nil {
		return nil, fmt.Errorf("主模型 %s@%s 不存在: %w", base, baseVer, err)
	}
	if base_.Status != StatusReady {
		return nil, fmt.Errorf("主模型 %s@%s 状态 %s（未就绪）", base, baseVer, base_.Status)
	}
	dv, err := DeriveVariant(*base_, v)
	if err != nil {
		return nil, err
	}
	// 已存在：一致性校验后幂等返回（Get 包装错误非 ErrNoRows——直接查表判存在性）
	var existStatus string
	gerr := r.DB.QueryRow(`SELECT status FROM models WHERE id=?`, base+"@"+v).Scan(&existStatus)
	if gerr == nil {
		existing, err := r.Get(base, v)
		if err != nil {
			return nil, err
		}
		if existing.Bits != dv.Bits || existing.Engine != dv.Engine {
			return nil, fmt.Errorf("变体 %s@%s 已存在且参数不一致（bits %d/%d engine %s/%s）",
				base, v, existing.Bits, dv.Bits, existing.Engine, dv.Engine)
		}
		return existing, nil
	} else if gerr != sql.ErrNoRows {
		return nil, gerr
	}
	// 登记：从主版本行复制（权重已在本地池），改 version=变体名、bits=变体位宽、
	// status=ready（同权重 + --quantization 在线量化，无需重新拉取/导入）。
	updated := r.NowFn().UTC().Format(time.RFC3339)
	q := "INSERT INTO models (id,name,version,source,status,vram_mb,quant,ctx_len,engine,updated_at)\n" +
		"SELECT name || '@' || ?, ?, ?, source, ?, vram_mb, ?, ctx_len, engine, ?\n" +
		"FROM models WHERE id = ?"
	res, err := r.DB.Exec(q, v, base, v, StatusReady, fmt.Sprint(dv.Bits), updated, base+"@"+baseVer)
	if err != nil {
		return nil, fmt.Errorf("登记变体 %s@%s 失败: %w", base, v, err)
	}
	if n, e := res.RowsAffected(); e == nil && n == 0 {
		return nil, fmt.Errorf("登记变体 %s@%s 影响 0 行（WHERE id=%q 未命中）", base, v, base+"@"+baseVer)
	}
	out, err := r.Get(base, v)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VariantInfo 变体登记信息。
type VariantInfo struct {
	Base   string `json:"base"`
	Name   string `json:"name"` // 变体名 int8/fp8/awq/gptq
	Bits   int    `json:"bits"`
	Status string `json:"status"`
}

// ListVariants 列出主模型 base 的全部已登记变体（全部 baseVer 共享同一变体名空间）。
func (r *Repo) ListVariants(base, baseVer string) ([]VariantInfo, error) {
	rows, err := r.DB.Query(`SELECT version, quant, status FROM models
		WHERE name=? AND version IN ('int8','int4','fp8','fp4','nvfp4','awq','gptq')
		ORDER BY version`, base)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VariantInfo{}
	for rows.Next() {
		var vi VariantInfo
		var quant string
		if err := rows.Scan(&vi.Name, &quant, &vi.Status); err != nil {
			return nil, err
		}
		_, _ = fmt.Sscanf(quant, "%d", &vi.Bits)
		vi.Base = base
		out = append(out, vi)
	}
	return out, rows.Err()
}

// QuantizationArg 变体名 → vLLM --quantization 参数值。空 = 该变体需预量化权重（无在线量化），调用方跳过。
func QuantizationArg(variant string) string {
	switch NormalizeVariant(variant) {
	case "awq":
		return "awq"
	case "gptq":
		return "gptq"
	case "fp8":
		return "fp8"
	case "int8":
		return "w8a8"
	default: // int4/fp4/nvfp4：vLLM 无在线量化，需预量化权重
		return ""
	}
}

// IsVariantVersion version 是否变体名（路由/报表判定用）。
func IsVariantVersion(v string) bool {
	switch NormalizeVariant(v) {
	case "int8", "int4", "fp8", "fp4", "nvfp4", "awq", "gptq":
		return true
	}
	return false
}

var _ = strings.TrimSpace

// BaseVersion 返回模型的主版本（非变体）中 UpdatedAt 最新的 ready 版本名。
// 变体部署（version=变体名）的权重目录指向主版本。
func (r *Repo) BaseVersion(name string) (string, error) {
	var ver string
	err := r.DB.QueryRow(`SELECT version FROM models
		WHERE name=? AND status=?
		AND version NOT IN ('int8','int4','fp8','fp4','nvfp4','awq','gptq')
		ORDER BY updated_at DESC LIMIT 1`, name, StatusReady).Scan(&ver)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("模型 %s 无就绪主版本", name)
	}
	return ver, err
}
