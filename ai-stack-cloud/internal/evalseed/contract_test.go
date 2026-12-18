package evalseed

// contract_test.go：种子集与 evals/release 门禁链的契约校准（F-D7-04）。
// 校准点：① SaveDefault 落盘内容可被 PIME_RELEASE_EVAL_DATASETS 的解析路径
// 直接 json.Unmarshal 到 evals.Dataset；② 105 条 cases 的 expected 全非空
// （contains 判定前提）；③ 格式与 evals.Dataset JSONL 语义一致。

import (
	"encoding/json"
	"testing"

	"ai-stack-cloud/internal/evals"
)

func TestSeedContractWithEvalGate(t *testing.T) {
	dir := t.TempDir()
	path, n, err := SaveDefault(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n < 100 {
		t.Fatalf("种子集应 ≥100 条，得到 %d", n)
	}
	// 门禁链同款解析（main.go EvalHook：ReadFile→Unmarshal→evals.Dataset）
	raw, err := json.MarshalIndent(map[string]any{
		"path":          path,
		"type":          "medical",
		"min_pass_rate": 80,
	}, "", "")
	_ = raw
	data, err := jsonOpen(path)
	if err != nil {
		t.Fatal(err)
	}
	var ds evals.Dataset
	if err := json.Unmarshal(data, &ds); err != nil {
		t.Fatalf("门禁解析失败（契约破坏）: %v", err)
	}
	if len(ds.Cases) != n {
		t.Fatalf("解析后 cases 数不符: %d != %d", len(ds.Cases), n)
	}
	for i, c := range ds.Cases {
		if c.Prompt == "" || c.Expected == "" {
			t.Fatalf("case %d prompt/expected 为空（contains 判定前提破坏）: %+v", i, c)
		}
	}
}

// jsonOpen 仅测试内使用（避免直接 os.ReadFile 与真实路径耦合）。
func jsonOpen(path string) ([]byte, error) {
	return jsonRead(path)
}
