package evalseed

// runner_calibration_test.go：种子集 × evals.Runner 真跑校准（F-D7-04 第二契约）。
// httptest 假端点回显 expected 关键词 → pass_rate 应 100%（contains 判定通路）；
// 假端点回显无关词 → pass_rate 应 0%（判定期望校准）。真 GPU 推理校准列深联测。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"ai-stack-cloud/internal/evals"
	"ai-stack-cloud/internal/store"
)

func seedDataset(t *testing.T) evals.Dataset {
	t.Helper()
	path, _, err := SaveDefault(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jsonRead(path)
	if err != nil {
		t.Fatal(err)
	}
	var ds evals.Dataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		t.Fatal(err)
	}
	return ds
}

func TestSeedRunPassAll(t *testing.T) {
	ds := seedDataset(t)
	// 只取前 10 条（105 条全跑没必要——通路校准）
	ds.Cases = ds.Cases[:10]
	// 假端点：按 prompt 匹配种子集里的 expected 回显（模拟完美模型）
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		q := req.Messages[len(req.Messages)-1].Content
		ans := ""
		for _, c := range ds.Cases {
			if c.Prompt == q {
				ans = "答案：" + c.Expected
				break
			}
		}
		if ans == "" {
			ans = "不知道"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": ans}}},
		})
	}))
	defer srv.Close()

	s, err := store.Open(filepath.Join(t.TempDir(), "e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st, err := evals.NewStore(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	er := &evals.Runner{}
	id, err := st.Create("seed-model", ds)
	if err != nil {
		t.Fatal(err)
	}
	res, err := er.Run(context.Background(), id, st, evals.Config{
		Endpoint: srv.URL + "/v1/chat/completions",
		APIKey:   "test",
		Model:    "seed-model",
	}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if res.PassRate < 99.9 {
		t.Fatalf("完美回显应 pass_rate≈100%%，得到 %.1f%%", res.PassRate)
	}
}

func TestSeedRunFailAll(t *testing.T) {
	ds := seedDataset(t)
	ds.Cases = ds.Cases[:5]
	// 假端点：全部回无关内容 → contains 全不中
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": "无法回答"}}},
		})
	}))
	defer srv.Close()
	s, err := store.Open(filepath.Join(t.TempDir(), "e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st, err := evals.NewStore(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	er := &evals.Runner{}
	id, err := st.Create("seed-model", ds)
	if err != nil {
		t.Fatal(err)
	}
	res, err := er.Run(context.Background(), id, st, evals.Config{
		Endpoint: srv.URL + "/v1/chat/completions", APIKey: "t", Model: "m",
	}, ds)
	if err != nil {
		t.Fatal(err)
	}
	if res.PassRate > 0.1 {
		t.Fatalf("无关回显应 pass_rate≈0%%，得到 %.1f%%", res.PassRate)
	}
}
