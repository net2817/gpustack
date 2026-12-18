package evals

// runner.go：评测执行器（批量推理 + 双轨打分）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Runner 评测执行器。
type Runner struct {
	Client *http.Client // nil = 默认（60s 超时）
	NowFn  func() time.Time
}

// chatResp OpenAI 兼容响应精简。
type chatResp struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

// chat 调一次 chat/completions。
func (r *Runner) chat(ctx context.Context, endpoint, apiKey, model, prompt string) (string, error) {
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	payload, _ := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
		"max_tokens": 512,
	})
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body[:min(120, len(body))])))
	}
	var cr chatResp
	if err := json.Unmarshal(body, &cr); err != nil {
		return "", fmt.Errorf("响应非 OpenAI 格式: %w", err)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("响应无 choices")
	}
	return cr.Choices[0].Message.Content, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// judgeResp judge 输出。
type judgeResp struct {
	Score  float64 `json:"score"`
	Reason string  `json:"reason"`
}

// judge LLM-as-Judge（rubric 填充 → 调 judge 端点 → 解 JSON；解析失败回退 0 分）。
func (r *Runner) judge(ctx context.Context, cfg Config, prompt, answer, expected string) (float64, string, error) {
	rubric := cfg.JudgePrompt
	if rubric == "" {
		rubric = JudgeRubric
	}
	fill := strings.NewReplacer("{prompt}", prompt, "{answer}", answer, "{expected}", expected)
	text, err := r.chat(ctx, cfg.JudgeEndpoint, cfg.APIKey, cfg.JudgeModel, fill.Replace(rubric))
	if err != nil {
		return 0, "", err
	}
	// 从回答中抠 JSON（宽容：找第一个 { 到最后一个 }）
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return 0, text, fmt.Errorf("judge 输出无 JSON")
	}
	var jr judgeResp
	if err := json.Unmarshal([]byte(text[start:end+1]), &jr); err != nil {
		return 0, text, fmt.Errorf("judge JSON 解析失败: %w", err)
	}
	if jr.Score < 1 {
		jr.Score = 1
	}
	if jr.Score > 5 {
		jr.Score = 5
	}
	return jr.Score, jr.Reason, nil
}

// Run 执行评测（阻塞；并发批量）。
func (r *Runner) Run(ctx context.Context, id int64, st *Store, cfg Config, ds Dataset) (*Result, error) {
	if err := st.SetStatus(id, StatusRunning); err != nil {
		return nil, err
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 4
	}
	now := time.Now
	if r.NowFn != nil {
		now = r.NowFn
	}
	details := make([]Detail, len(ds.Cases))
	sem := make(chan struct{}, cfg.Concurrency)
	var wg sync.WaitGroup
	for i, c := range ds.Cases {
		wg.Add(1)
		go func(i int, c Case) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d := Detail{Idx: i, Prompt: c.Prompt, Expected: c.Expected}
			start := now()
			answer, err := r.chat(ctx, cfg.Endpoint, cfg.APIKey, cfg.Model, c.Prompt)
			d.Latency = float64(now().Sub(start).Milliseconds())
			if err != nil {
				d.Error = err.Error()
				details[i] = d
				return
			}
			d.Answer = answer
			// 打分双轨
			switch {
			case c.Expected != "" && cfg.JudgeEndpoint == "":
				// 纯精确/包含
				if answer == c.Expected {
					d.Match, d.Score, d.Pass = "exact", 1, true
				} else if strings.Contains(answer, c.Expected) {
					d.Match, d.Score, d.Pass = "contains", 1, true
				} else {
					d.Match, d.Score, d.Pass = "none", 0, false
				}
			case cfg.JudgeEndpoint != "":
				score, reason, jerr := r.judge(ctx, cfg, c.Prompt, answer, c.Expected)
				d.Match = "judge"
				d.Score = score
				d.Pass = score >= 3
				if jerr != nil {
					d.Error = "judge: " + jerr.Error()
					d.Match = "none"
					d.Score = 0
					d.Pass = false
				} else if reason != "" {
					d.Answer = answer + "\n[judge] " + reason
				}
			default:
				d.Match, d.Score, d.Pass = "none", 0, false // 无 expected 无 judge：无法判
			}
			details[i] = d
		}(i, c)
	}
	wg.Wait()

	// 汇总
	res := Result{ID: id, Model: cfg.Model, Status: StatusDone, Total: len(ds.Cases), Details: details}
	var latSum float64
	var latN int
	for _, d := range details {
		if d.Error != "" {
			res.Errors++
		}
		if d.Match == "exact" || d.Match == "contains" {
			res.Passed++
		}
		if d.Match == "judge" {
			res.Judged++
			res.AvgScore += d.Score
		}
		if d.Pass {
			res.PassRate++
		}
		if d.Error == "" {
			latSum += d.Latency
			latN++
		}
	}
	if len(ds.Cases) > 0 {
		res.PassRate = res.PassRate / float64(len(ds.Cases)) * 100
	}
	if res.Judged > 0 {
		res.AvgScore = res.AvgScore / float64(res.Judged)
	}
	if latN > 0 {
		res.AvgLatency = latSum / float64(latN)
	}
	if err := st.SaveResult(id, res); err != nil {
		return nil, err
	}
	return &res, nil
}
