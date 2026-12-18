// Package catalog 实现模型目录（PRD v2.0 N-7，对标补齐第二批）。
//
// 定位：可导入模型的「元数据登记簿」——在权重下载完成之前就知道
// 参数量 / 位宽 / 上下文 / 引擎 / 显存估算，供三个消费方：
//
//  1. C02 调度：Import 前用 EstimateVRAMMB 判断目标节点放不放得下（不等预下载）
//  2. 控制台 C13：目录浏览 + 表单预填（Prefill 直接给 modelctl.Metadata）
//  3. 运维：目录条目带 repo（hf/ms）与备注，登记口径与 Lark「LLM部署」表对齐
//
// 数据边界（可核验原则）：内置条目只用官方公开的参数量与上下文长度；
// 不确定的模型（如院内自登记的 Qwen4-35B-A3B）不写死数值，由目录 JSON 扩展
// （LoadJSON 覆盖/追加），条目备注注明来源。
//
// 显存估算口径（EstimateVRAMMB）：
//
//	权重 = ParamsB × 1e9 × (Bits/8) 字节
//	KV   = KVBytesPerToken × ctxTokens（未登记时按权重 ×15% 粗估，标注 estimated）
package catalog

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"ai-stack-cloud/internal/modelctl"
)

// Type 模型用途分类。
const (
	TypeLLM       = "llm"       // 生成
	TypeEmbedding = "embedding" // 向量
	TypeReranker  = "reranker"  // 重排
	TypeVLM       = "vlm"       // 多模态
)

// Entry 目录条目。
type Entry struct {
	Name    string  `json:"name"`     // 平台内模型名（Import 的 name）
	Family  string  `json:"family"`   // 模型家族（qwen3 / bge …）
	Type    string  `json:"type"`     // llm / embedding / reranker / vlm
	RepoHF  string  `json:"repo_hf"`  // HuggingFace repo（org/name，可空）
	RepoMS  string  `json:"repo_ms"`  // ModelScope repo（可空）
	ParamsB float64 `json:"params_b"` // 参数量（十亿）
	Bits    int     `json:"bits"`     // 默认位宽（16=bf16）
	CtxLen  int     `json:"ctx_len"`  // 上下文上限
	Engine  string  `json:"engine"`   // 推荐引擎（vllm / sglang …）
	// KVBytesPerToken 每 token KV cache 字节数（2×layers×hidden×kv_bits/8）；
	// 0 = 未登记，估算退化为权重 ×15%。
	KVBytesPerToken int64  `json:"kv_bytes_per_token,omitempty"`
	License         string `json:"license,omitempty"`
	Notes           string `json:"notes,omitempty"`
}

// Catalog 目录（内置种子 + JSON 扩展覆盖）。
type Catalog struct {
	entries map[string]*Entry // key = Name（小写）
}

// Default 内置种子目录。
func Default() *Catalog {
	c := &Catalog{entries: map[string]*Entry{}}
	for i := range builtinSeed {
		e := builtinSeed[i]
		c.entries[strings.ToLower(e.Name)] = &e
	}
	return c
}

// LoadJSON 从文件加载扩展目录：同名覆盖内置，其余追加。
// 文件不存在不是错误（返回 nil）；格式错误才是。
func (c *Catalog) LoadJSON(path string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.LoadBytes(b)
}

// LoadBytes 解析并合并 JSON 条目数组。
func (c *Catalog) LoadBytes(b []byte) error {
	var incoming []Entry
	if err := json.Unmarshal(b, &incoming); err != nil {
		return fmt.Errorf("目录 JSON 解析失败: %w", err)
	}
	for i := range incoming {
		e := incoming[i]
		if e.Name == "" {
			return fmt.Errorf("目录条目缺 name")
		}
		if e.ParamsB <= 0 {
			return fmt.Errorf("目录条目 %s 缺 params_b（估算与调度都依赖它）", e.Name)
		}
		if e.Bits == 0 {
			e.Bits = 16
		}
		if e.Engine == "" {
			e.Engine = "vllm"
		}
		c.entries[strings.ToLower(e.Name)] = &e
	}
	return nil
}

// Lookup 精确查名（大小写不敏感）。
func (c *Catalog) Lookup(name string) (*Entry, bool) {
	e, ok := c.entries[strings.ToLower(name)]
	return e, ok
}

// Search 按 name/family/repo 子串过滤（空 query = 全量，按 name 排序）。
func (c *Catalog) Search(query string) []*Entry {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []*Entry
	for _, e := range c.entries {
		if q == "" ||
			strings.Contains(strings.ToLower(e.Name), q) ||
			strings.Contains(strings.ToLower(e.Family), q) ||
			strings.Contains(strings.ToLower(e.RepoHF), q) ||
			strings.Contains(strings.ToLower(e.RepoMS), q) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ByType 列出某用途的全部条目。
func (c *Catalog) ByType(t string) []*Entry {
	var out []*Entry
	for _, e := range c.Search("") {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

// WeightsMB 权重占用（MiB）。
func (e *Entry) WeightsMB() int64 {
	return int64(e.ParamsB*1e9*float64(e.Bits)/8) >> 20
}

// EstimateVRAMMB 估算推理显存占用（MiB）＝权重 + KV cache。
// ctxTokens ≤ 0 时取条目 CtxLen。
func (e *Entry) EstimateVRAMMB(ctxTokens int64) (weights int64, kv int64, kvEstimated bool) {
	if ctxTokens <= 0 {
		ctxTokens = int64(e.CtxLen)
	}
	weights = e.WeightsMB()
	if e.KVBytesPerToken > 0 && ctxTokens > 0 {
		return weights, ctxTokens * e.KVBytesPerToken >> 20, false
	}
	return weights, weights * 15 / 100, true // 未登记 KV 系数：权重 15% 粗估
}

// Prefill 把目录条目落到 modelctl.Import 的元数据（调度/表单两用）。
// source 优先 hf://，其次 ms://；version 由调用方给（如日期或 tag）。
func (e *Entry) Prefill(version string) *modelctl.Metadata {
	var source string
	switch {
	case e.RepoHF != "":
		source = "hf://" + e.RepoHF
	case e.RepoMS != "":
		source = "ms://" + e.RepoMS
	}
	return &modelctl.Metadata{
		Name: e.Name, Version: version, Source: source,
		ParamsB: e.ParamsB, Bits: e.Bits, CtxLen: e.CtxLen, Engine: e.Engine,
	}
}
