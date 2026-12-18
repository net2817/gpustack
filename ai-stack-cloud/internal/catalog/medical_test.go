package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// medical_test.go：F-D7-01 目录种子 + F-D7-02 PII 规则面验收。

// 医疗目录 JSON 可被 LoadJSON 消化（path 签名，落盘临时文件）。
func TestMedicalCatalogJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "medical-catalog.json")
	if err := os.WriteFile(path, []byte(MedicalCatalogJSON), 0644); err != nil {
		t.Fatal(err)
	}
	c := Default()
	if err := c.LoadJSON(path); err != nil {
		t.Fatalf("医疗目录 JSON 加载失败: %v", err)
	}
	// 同名追加后可 Lookup（medgemma-4b-it 可查）
	e, ok := c.Lookup("medgemma-4b-it")
	if !ok || e.Family != "medgemma" {
		t.Fatalf("目录加载后 medgemma-4b-it 应可查: %+v ok=%v", e, ok)
	}
}

// 每条医疗 Entry：license 必填（医疗场景门控/许可证强制）+ engine 合法。
func TestMedicalEntriesFields(t *testing.T) {
	if len(MedicalEntries) < 5 {
		t.Fatalf("医疗种子应 ≥5 条: %d", len(MedicalEntries))
	}
	for _, e := range MedicalEntries {
		if e.License == "" {
			t.Fatalf("%s 缺 license（医疗场景强制）", e.Name)
		}
		if e.Engine == "" {
			t.Fatalf("%s 缺 engine", e.Name)
		}
		if e.RepoHF == "" {
			t.Fatalf("%s 缺 repo_hf", e.Name)
		}
	}
	// gated 模型必须 Notes 标注
	for _, e := range MedicalEntries {
		if strings.Contains(strings.ToLower(e.License), "gemma") && !strings.Contains(e.Notes, "gated") &&
			!strings.Contains(e.Notes, "token") && !strings.Contains(e.Notes, "条款") {
			t.Fatalf("%s gemma 类许可证须标注 gated/条款: %s", e.Name, e.Notes)
		}
	}
}

// JSON 形状与 Entry 字段对齐（entries 数组可反序列化为 []Entry）。
func TestMedicalCatalogJSONShape(t *testing.T) {
	var entries []Entry
	if err := json.Unmarshal([]byte(MedicalCatalogJSON), &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(MedicalEntries) {
		t.Fatalf("JSON 条数与种子不齐: %d vs %d", len(entries), len(MedicalEntries))
	}
}

// F-D7-02 PII 规则：正则可编译 + 抽样匹配（手机号/身份证/住院号）。
func TestPIIPatterns(t *testing.T) {
	samples := []string{
		"联系电话 13812345678",
		"身份证 110101199003074512X",
		"住院号: XY20261201",
		"就诊时间 2026-12-19 10:30",
	}
	for i, pat := range PIIPatterns {
		re, err := regexp.Compile(pat)
		if err != nil {
			t.Fatalf("PIIPatterns[%d] 编译失败: %v", i, err)
		}
		if i < len(samples) && !re.MatchString(samples[i]) {
			t.Fatalf("PIIPatterns[%d] 未命中样例 %q: %s", i, samples[i], pat)
		}
	}
}
