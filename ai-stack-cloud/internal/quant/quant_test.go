package quant

import (
	"strings"
	"testing"
)

// quant_test.go：F-O-02/03/05 验收——量化边界、推荐表、流水线门禁。

// F-O-05 边界：3090（Ampere）不支持 fp8；H100 支持；3090 int8/awq 可行。
func TestQuantBoundary(t *testing.T) {
	ok, reason := QuantAllowed("RTX 3090", "fp8")
	if ok {
		t.Fatal("3090 不应支持 fp8")
	}
	if !strings.Contains(reason, "可行位") || !strings.Contains(reason, "int8") {
		t.Fatalf("拒绝原因应含可行位清单: %s", reason)
	}
	if ok2, _ := QuantAllowed("H100", "fp8"); !ok2 {
		t.Fatal("H100 应支持 fp8")
	}
	if ok3, _ := QuantAllowed("RTX 3090", "awq"); !ok3 {
		t.Fatal("3090 应支持 awq")
	}
	if ok4, _ := QuantAllowed("L4", "fp8"); !ok4 {
		t.Fatal("L4（Ada）应支持 fp8")
	}
	if ok5, _ := QuantAllowed("RTX 3090", "unicorn"); ok5 {
		t.Fatal("未登记变体应拒绝")
	}
}

// F-O-03 推荐表：三档并发参数差异 + 校准注记；7B 在 24G 卡压上下文。
func TestRecommendParams(t *testing.T) {
	r1, err := RecommendParams("RTX 3090", 0.5, "low")
	if err != nil {
		t.Fatal(err)
	}
	if r1.MaxBatchSize != 8 || r1.MaxModelLen != 32768 {
		t.Fatalf("low 档错: %+v", r1)
	}
	r2, err := RecommendParams("RTX 3090", 0.5, "high")
	if err != nil {
		t.Fatal(err)
	}
	if r2.MaxBatchSize != 32 || r2.MaxModelLen != 8192 {
		t.Fatalf("high 档错: %+v", r2)
	}
	// 7B 在 24G 卡：上下文压 8K + 注记说明
	r3, err := RecommendParams("RTX 3090", 7, "mid")
	if err != nil {
		t.Fatal(err)
	}
	if r3.MaxModelLen != 8192 {
		t.Fatalf("7B/24G 应压 8K: %+v", r3)
	}
	if !strings.Contains(r3.CalibrationNote, "偏差") || !strings.Contains(r3.CalibrationNote, "RTX 3090") {
		t.Fatalf("校准注记应可解释: %s", r3.CalibrationNote)
	}
	// 非法档位
	if _, err := RecommendParams("RTX 3090", 0.5, "turbo"); err == nil {
		t.Fatal("非法档位应拒绝")
	}
	// 未登记卡型
	if _, err := RecommendParams("RTX 4090Ti", 0.5, "low"); err == nil {
		t.Fatal("未登记卡型应拒绝")
	}
}

// F-O-02 流水线：边界前置拒绝 + 三阶段 + eval 门禁拦截 register。
func TestPipeline(t *testing.T) {
	// 3090 + fp8 → 构建即拒绝
	if _, err := NewPipeline("job-1", "qwen@v1", "ds@v1", "fp8", "RTX 3090", ""); err == nil {
		t.Fatal("3090 fp8 流水线应拒绝")
	}
	// 3090 + awq → 三阶段
	p, err := NewPipeline("job-1", "qwen@v1", "med-qa@v2", "awq", "RTX 3090", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Stages) != 3 {
		t.Fatalf("应三阶段: %d", len(p.Stages))
	}
	if !strings.Contains(p.Stages[0].Command, "llmcompressor") || !strings.Contains(p.Stages[0].Command, "job-1") {
		t.Fatalf("export 命令错: %s", p.Stages[0].Command)
	}
	if !strings.Contains(p.Stages[2].Command, "register") {
		t.Fatalf("register 阶段错: %s", p.Stages[2].Command)
	}
	// export 完成
	if err := p.Advance("export", "done", "ok"); err != nil {
		t.Fatal(err)
	}
	// eval 不达标 → register blocked（门禁拦截）
	if err := p.Advance("eval", "failed", "pass_rate 45% < 70%"); err != nil {
		t.Fatal(err)
	}
	if p.Stages[2].Status != "blocked" || !strings.Contains(p.Stages[2].Log, "门禁拦截") {
		t.Fatalf("register 应被门禁拦截: %+v", p.Stages[2])
	}
	// 未知阶段
	if err := p.Advance("unknown", "done", ""); err == nil {
		t.Fatal("未知阶段应报错")
	}
	// 自定义导出模板
	p2, _ := NewPipeline("job-2", "m@v1", "d@v1", "int8", "H100", "mo export --job {job} --scheme {variant}")
	if !strings.Contains(p2.Stages[0].Command, "mo export --job job-2 --scheme int8") {
		t.Fatalf("自定义模板渲染错: %s", p2.Stages[0].Command)
	}
}
