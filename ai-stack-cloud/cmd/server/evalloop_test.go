package main

import (
	"strings"
	"testing"

	"ai-stack-cloud/internal/evals"
)

// evalloop_test.go：F-OB-03 后半——采样转数据集的格式闭环。

// parseDatasetJSON：meta 行跳过、JSONL 转 cases、空行容忍。
func TestParseDatasetJSON(t *testing.T) {
	full := `{"_meta":{"source":"online","sampled":2,"rate":0.10,"ts":"2026-12-19T01:00:00Z"}}
{"prompt":"[采样回放 trace#0] prompt_tokens=100 completion_tokens=50 route=r1","expected":""}
{"prompt":"[采样回放 trace#4] prompt_tokens=80 completion_tokens=40 route=r2","expected":""}
`
	out := parseDatasetJSON(full)
	if !strings.Contains(out, `"cases"`) {
		t.Fatalf("应产出 cases: %s", out)
	}
	if !strings.Contains(out, `trace#0`) || !strings.Contains(out, `trace#4`) {
		t.Fatalf("两条回放应在 cases: %s", out)
	}
	if strings.Contains(out, "_meta") {
		t.Fatalf("meta 行不应进 cases: %s", out)
	}
}

// 全 meta 输入（采样 0 条）→ 空 cases。
func TestParseDatasetJSONEmpty(t *testing.T) {
	out := parseDatasetJSON(`{"_meta":{"source":"online","sampled":0}}`)
	if !strings.Contains(out, `"cases":null`) && !strings.Contains(out, `"cases":[]`) {
		t.Fatalf("空 cases 应容忍: %s", out)
	}
}

// startEvalLoop 关闭条件：model 空 / hours=0。
func TestStartEvalLoopDisabled(t *testing.T) {
	if startEvalLoop(evalLoopConfig{Model: "", Hours: 6}, nil, nil, evals.Config{}, nil, func(string, ...any) {}) {
		t.Fatal("model 空应不启动")
	}
	if startEvalLoop(evalLoopConfig{Model: "m1", Hours: 0}, nil, nil, evals.Config{}, nil, func(string, ...any) {}) {
		t.Fatal("hours=0 应不启动")
	}
}


