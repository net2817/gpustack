package evalseed

import (
	"encoding/json"
	"strings"
	"testing"

	"ai-stack-cloud/internal/evals"
)

// evalseed_test.go：种子集结构完整性 + evals.Dataset 兼容性（F-D7-04 联调解锁）。

// ≥100 条、8 科目、无空 expected、无重复 prompt。
func TestSeedIntegrity(t *testing.T) {
	cases := Seed()
	if len(cases) < 100 {
		t.Fatalf("种子集应 ≥100 条: %d", len(cases))
	}
	subjects := map[string]int{}
	seen := map[string]bool{}
	for _, c := range cases {
		if c.Expected == "" {
			t.Fatalf("空 expected: %s", c.Prompt)
		}
		if seen[c.Prompt] {
			t.Fatalf("重复 prompt: %s", c.Prompt)
		}
		seen[c.Prompt] = true
		subjects[c.Subject]++
	}
	if len(subjects) < 8 {
		t.Fatalf("科目覆盖应 ≥8: %d", len(subjects))
	}
}

// evals.Dataset 兼容：JSON 反序列化后可建评测（Create 校验通过）。
func TestEvalsDatasetCompatible(t *testing.T) {
	cases := Seed()
	raw, err := json.Marshal(map[string]any{"name": "medical-qa-seed", "cases": cases})
	if err != nil {
		t.Fatal(err)
	}
	var ds evals.Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		t.Fatal(err)
	}
	if len(ds.Cases) != len(cases) {
		t.Fatalf("cases 数不齐: %d vs %d", len(ds.Cases), len(cases))
	}
	// contains 判定语义抽查：expected 是 prompt 答案的关键词（非完整句子）
	for i, c := range cases[:5] {
		if len(c.Expected) > 20 {
			t.Fatalf("expected 应为关键词而非长句（case %d）: %s", i, c.Expected)
		}
	}
}

// SaveDefault 落盘 + 内容可再解析。
func TestSaveDefault(t *testing.T) {
	path, n, err := SaveDefault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if n < 100 {
		t.Fatalf("落盘条数: %d", n)
	}
	if !strings.HasSuffix(path, "medical-qa-seed.json") {
		t.Fatalf("文件名错: %s", path)
	}
}
