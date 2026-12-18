package catalog

// catalog_test.go：目录查找 / 预填 / 显存估算 / JSON 扩展。

import (
	"strings"
	"testing"

	"ai-stack-cloud/internal/modelctl"
)

func TestDefaultSeed(t *testing.T) {
	c := Default()
	if len(c.Search("")) != len(builtinSeed) {
		t.Fatalf("种子条目数 %d ≠ %d", len(c.Search("")), len(builtinSeed))
	}
	e, ok := c.Lookup("Qwen2.5-7B-Instruct") // 大小写不敏感
	if !ok {
		t.Fatal("查不到 qwen2.5-7b-instruct")
	}
	if e.ParamsB != 7.6 || e.CtxLen != 32768 || e.RepoHF != "Qwen/Qwen2.5-7B-Instruct" {
		t.Errorf("条目字段不符: %+v", e)
	}
	// 分类检索
	if len(c.ByType(TypeEmbedding)) != 2 {
		t.Errorf("embedding 条目数 %d ≠ 2", len(c.ByType(TypeEmbedding)))
	}
	if len(c.ByType(TypeReranker)) != 1 {
		t.Errorf("reranker 条目数 %d ≠ 1", len(c.ByType(TypeReranker)))
	}
}

func TestSearch(t *testing.T) {
	c := Default()
	if got := len(c.Search("qwen3")); got != 3 { // 4b / embedding / reranker
		t.Errorf("qwen3 应命中 3 条，得到 %d", got)
	}
	if got := len(c.Search("BAAI")); got != 1 {
		t.Errorf("按 repo 搜索应命中 1 条，得到 %d", got)
	}
	if got := len(c.Search("  ")); got != len(builtinSeed) {
		t.Errorf("空白 query 应返回全量")
	}
}

func TestWeightsMB(t *testing.T) {
	c := Default()
	e, _ := c.Lookup("qwen2.5-7b-instruct")
	// 7.6B × 2 bytes = 15.2e9 bytes ≈ 14,496 MiB
	got := e.WeightsMB()
	if got < 14000 || got > 15000 {
		t.Errorf("7B bf16 权重应在 14–15 GiB，得到 %d MiB", got)
	}
	// bge-m3：0.57B × 2 = 1.14e9 ≈ 1087 MiB
	e2, _ := c.Lookup("bge-m3")
	if g := e2.WeightsMB(); g < 1000 || g > 1200 {
		t.Errorf("bge-m3 权重应在 ~1.1 GiB，得到 %d MiB", g)
	}
}

func TestEstimateVRAM(t *testing.T) {
	c := Default()
	e, _ := c.Lookup("qwen2.5-7b-instruct")
	w, kv, est := e.EstimateVRAMMB(0)
	if w != e.WeightsMB() {
		t.Errorf("weights=%d", w)
	}
	if !est {
		t.Errorf("种子未登记 KVBytesPerToken，kv 应标记 estimated")
	}
	if kv != w*15/100 {
		t.Errorf("kv 粗估应为权重 15%%: %d", kv)
	}
	// 显式登记 KV 系数：2×36 层×3584 hidden×2 bytes（Qwen2.5-7B 实际层数/隐层）
	e.KVBytesPerToken = 2 * 36 * 3584 * 2 // = 516,096 B/token
	_, kv2, est2 := e.EstimateVRAMMB(32768)
	if est2 {
		t.Errorf("登记后不应再标 estimated")
	}
	// 516096 × 32768 = 16.9e9 bytes ≈ 16,129 MiB
	if kv2 < 15000 || kv2 > 17000 {
		t.Errorf("32k 上下文 KV 应 ~16 GiB，得到 %d MiB", kv2)
	}
}

func TestPrefill(t *testing.T) {
	c := Default()
	e, _ := c.Lookup("qwen3-embedding-4b")
	m := e.Prefill("20261216")
	if m.Name != "qwen3-embedding-4b" || m.Version != "20261216" {
		t.Errorf("name/version 不符: %+v", m)
	}
	if m.Source != "hf://Qwen/Qwen3-Embedding-4B" {
		t.Errorf("source=%s", m.Source)
	}
	if m.Bits != 16 || m.CtxLen != 32768 || m.Engine != "vllm" {
		t.Errorf("bits/ctx/engine 不符: %+v", m)
	}
	if m.ParamsB != 4.0 {
		t.Errorf("params_b=%v", m.ParamsB)
	}
	// Prefill 产物可直接进 Repo.Import 的元数据结构（编译期约束）
	var _ *modelctl.Metadata = m
}

func TestLoadJSON(t *testing.T) {
	c := Default()
	// 覆盖 + 追加
	j := `[
		{"name":"qwen3-4b","params_b":4.2,"bits":8,"ctx_len":40960,"notes":"院内 FP8 实测登记"},
		{"name":"qwen4-35b-a3b","type":"llm","params_b":35.0,"ctx_len":262144,
		 "notes":"来源：院内部署记录（Qwen4-35B-A3B-FP8，59GB 权重）；参数量以部署登记为准"}
	]`
	if err := c.LoadBytes([]byte(j)); err != nil {
		t.Fatalf("LoadBytes: %v", err)
	}
	e, ok := c.Lookup("qwen3-4b")
	if !ok || e.ParamsB != 4.2 || e.Bits != 8 {
		t.Errorf("覆盖失败: %+v", e)
	}
	e2, ok := c.Lookup("QWEN4-35B-A3B")
	if !ok || e2.Type != TypeLLM || e2.CtxLen != 262144 {
		t.Errorf("追加失败: %+v ok=%v", e2, ok)
	}
	if !strings.Contains(e2.Notes, "部署登记") {
		t.Errorf("备注丢失: %s", e2.Notes)
	}
	if len(c.Search("")) != len(builtinSeed)+1 {
		t.Errorf("覆盖不应增加条目数")
	}
	// 非法条目拒绝
	if err := c.LoadBytes([]byte(`[{"name":"bad"}]`)); err == nil {
		t.Error("缺 params_b 应拒绝")
	}
	if err := c.LoadBytes([]byte(`not json`)); err == nil {
		t.Error("非法 JSON 应拒绝")
	}
}
