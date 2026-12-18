package evals

// evals_test.go：JSONL 解析 / 双轨打分（exact/contains/judge）/ 并发执行 / 报告落库。

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func setup(t *testing.T) (*Store, *Runner) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "e.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return st, &Runner{}
}

// mockEndpoint 评测目标：按 prompt 关键词回答案。
func mockEndpoint() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		q := ""
		if len(req.Messages) > 0 {
			q = req.Messages[0].Content
		}
		var answer string
		switch {
		case strings.Contains(q, "首都"):
			answer = "北京"
		case strings.Contains(q, "相加"):
			answer = "12"
		default:
			answer = "我不知道"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": answer}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 3},
		})
	}))
}

// mockJudge LLM-as-Judge：返回固定 JSON 分。
func mockJudge(score float64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := `{"score":` + jsonNum(score) + `,"reason":"基本正确"}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{
				"role": "assistant", "content": content}}},
		})
	}))
}

func jsonNum(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

func TestParseJSONL(t *testing.T) {
	ds, skipped, err := ParseJSONL([]byte("\n{\"prompt\":\"q1\",\"expected\":\"a1\"}\n{\"prompt\":\"q2\"}\nbad line\n{\"prompt\":\"\"}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Cases) != 2 || skipped != 2 {
		t.Errorf("cases=%d skipped=%d", len(ds.Cases), skipped)
	}
	if ds.Cases[0].Expected != "a1" || ds.Cases[1].Expected != "" {
		t.Errorf("解析不符: %+v", ds.Cases)
	}
}

func TestRunExactMatch(t *testing.T) {
	st, runner := setup(t)
	up := mockEndpoint()
	defer up.Close()
	id, err := st.Create("demo-model", Dataset{Cases: []Case{
		{Prompt: "中国的首都？", Expected: "北京"},   // exact
		{Prompt: "3+9 相加等于", Expected: "12"}, // contains（回答"12"）
		{Prompt: "无关问题", Expected: "正确答案"},   // none
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := runner.Run(context.Background(), id, st, Config{Endpoint: up.URL, Model: "demo-model"},
		Dataset{Cases: []Case{
			{Prompt: "中国的首都？", Expected: "北京"},
			{Prompt: "3+9 相加等于", Expected: "12"},
			{Prompt: "无关问题", Expected: "正确答案"},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 3 || res.Passed != 2 || res.Errors != 0 {
		t.Errorf("结果不符: %+v", res)
	}
	if res.PassRate < 66 || res.PassRate > 67 {
		t.Errorf("pass_rate=%v（期望 66.7）", res.PassRate)
	}
	// 落库可查
	got, err := st.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusDone || len(got.Details) != 3 {
		t.Errorf("落库不符: %+v", got)
	}
	if got.Details[0].Match != "exact" || got.Details[1].Match != "exact" || got.Details[2].Match != "none" {
		t.Errorf("match 类型不符: %+v", got.Details)
	}
	// List
	list, _ := st.List()
	if len(list) != 1 || list[0].Status != StatusDone {
		t.Errorf("List 不符: %+v", list)
	}
}

func TestRunJudge(t *testing.T) {
	st, runner := setup(t)
	up := mockEndpoint()
	defer up.Close()
	judge := mockJudge(4)
	defer judge.Close()
	id, _ := st.Create("m2", Dataset{Cases: []Case{{Prompt: "问"}}})
	res, err := runner.Run(context.Background(), id, st, Config{
		Endpoint: up.URL, Model: "m2",
		JudgeEndpoint: judge.URL, JudgeModel: "strong-model",
	}, Dataset{Cases: []Case{{Prompt: "问"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Judged != 1 || res.AvgScore != 4 || !res.Details[0].Pass {
		t.Errorf("judge 结果不符: %+v", res)
	}
	if !strings.Contains(res.Details[0].Answer, "[judge] 基本正确") {
		t.Errorf("judge 理由未附加: %s", res.Details[0].Answer)
	}
}

func TestRunJudgeBadOutput(t *testing.T) {
	st, runner := setup(t)
	up := mockEndpoint()
	defer up.Close()
	// judge 输出非 JSON → 该条 error，score 0
	judge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": "我觉得挺好的"}}},
		})
	}))
	defer judge.Close()
	id, _ := st.Create("m3", Dataset{Cases: []Case{{Prompt: "问"}}})
	res, err := runner.Run(context.Background(), id, st, Config{
		Endpoint: up.URL, Model: "m3", JudgeEndpoint: judge.URL, JudgeModel: "j",
	}, Dataset{Cases: []Case{{Prompt: "问"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Details[0].Error == "" || res.Details[0].Score != 0 {
		t.Errorf("坏 judge 输出应计 error: %+v", res.Details[0])
	}
}

func TestRunConcurrencyAndErrors(t *testing.T) {
	st, runner := setup(t)
	// 上游 500 → 全 error，报告 errors=3 且不 panic
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer up.Close()
	id, _ := st.Create("m4", Dataset{Cases: []Case{{Prompt: "a"}, {Prompt: "b"}, {Prompt: "c"}}})
	res, err := runner.Run(context.Background(), id, st, Config{Endpoint: up.URL, Model: "m4", Concurrency: 3},
		Dataset{Cases: []Case{{Prompt: "a"}, {Prompt: "b"}, {Prompt: "c"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Errors != 3 || res.Passed != 0 {
		t.Errorf("全错场景: %+v", res)
	}
}
