// Package bench 实现内置基准压测器（PRD F-O-04，N4，P1）——aiperf 思路的平台化实现。
//
// 能力：对 OpenAI 兼容端点（网关或引擎直连）按并发/时长压测，产出
// TTFT/P99/吞吐/错误率 报告——发布/变体上线前跑标准压测，结果挂到发布单
// （PRD 验收原文）；同时为 F-O-03 推荐表回填实测 P99 偏差。
//
// 形态：Bench（进程内跑，非 jobs 子任务——压测器自身不需要 GPU，被压端才有）。
// 并发模型：N goroutine × 每协程串行发 chat 请求（stream=false 简化；
// TTFT 用首字节到达时间近似——与 trace.Span.TTFTMs 同口径）。
// 结果面：与 abtest.ArmMetrics 对齐（可互转）。
//
// PRD 验收「结果自动挂到发布单」：Run 返回 Report（JSON 可入 releases.details）。
package bench

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"
)

// Config 压测配置。
type Config struct {
	Endpoint    string  // OpenAI 兼容端点（含 /v1/chat/completions）
	APIKey      string  // 业务 Key
	Model       string  // 被压路由/模型名
	Concurrency int     // 并发数（默认 4）
	Duration    time.Duration // 压测时长（默认 30s；aiperf 思路的时长驱动）
	Prompt      string  // 压测 prompt（默认固定短句；多轮长度可后续扩展）
	MaxTokens   int     // 每请求 max_tokens（默认 32——压测不追求长输出）
	Timeout     time.Duration   // 单请求超时（默认 60s）
}

// Report 压测报告。
type Report struct {
	Endpoint    string  `json:"endpoint"`
	Model       string  `json:"model"`
	Concurrency int     `json:"concurrency"`
	DurationS   float64 `json:"duration_s"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
	ErrorPct    float64 `json:"error_pct"`
	TokensPerS  float64 `json:"tokens_per_s"`   // 端到端吞吐（comp tokens / duration）
	TTFTAvgMs   float64 `json:"ttft_avg_ms"`
	TTFTP99Ms   float64 `json:"ttft_p99_ms"`
	TotalAvgMs  float64 `json:"total_avg_ms"`
	TotalP99Ms  float64 `json:"total_p99_ms"`
}

// Bench 压测器。
type Bench struct {
	Client *http.Client
	NowFn  func() time.Time
}

// New 创建。
func New() *Bench { return &Bench{NowFn: time.Now} }

// Run 执行压测（阻塞至 Duration 结束）。
// 错误语义：配置错误立即返回；请求级错误计入 Errors（压测不中断）。
func (b *Bench) Run(cfg Config) (*Report, error) {
	if cfg.Endpoint == "" || cfg.Model == "" {
		return nil, fmt.Errorf("endpoint 与 model 必填")
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 4
	}
	if cfg.Duration <= 0 {
		cfg.Duration = 30 * time.Second
	}
	if cfg.Prompt == "" {
		cfg.Prompt = "Say hello in one sentence."
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 32
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	client := b.Client
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}

	type sample struct {
		ttftMs, totalMs float64
		compTok         int64
		isErr           bool
	}
	var mu sync.Mutex
	var samples []sample
	deadline := b.NowFn().Add(cfg.Duration)
	start := b.NowFn()

	var wg sync.WaitGroup
	for w := 0; w < cfg.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b.NowFn().Before(deadline) {
				payload, _ := json.Marshal(map[string]any{
					"model": cfg.Model,
					"messages": []map[string]string{{"role": "user", "content": cfg.Prompt}},
					"max_tokens": cfg.MaxTokens,
					"stream": false,
				})
				reqStart := b.NowFn()
				req, err := http.NewRequest("POST", cfg.Endpoint, bytes.NewReader(payload))
				if err != nil {
					mu.Lock(); samples = append(samples, sample{isErr: true}); mu.Unlock()
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
				req.Header.Set("X-API-Key", cfg.APIKey)
				resp, err := client.Do(req)
				if err != nil {
					mu.Lock(); samples = append(samples, sample{isErr: true}); mu.Unlock()
					continue
				}
				firstByte := time.Time{}
				if resp.StatusCode < 300 {
					// TTFT 近似：读到第一个字节的时间（非流式=响应头后首个 body chunk）
					buf := make([]byte, 1)
					if _, err := resp.Body.Read(buf); err == nil {
						firstByte = b.NowFn()
					}
					rest, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					total := b.NowFn()
					// usage 抽取
					var body struct {
						Usage struct {
							CompletionTokens int64 `json:"completion_tokens"`
						} `json:"usage"`
					}
					var compTok int64
					full := append(buf, rest...)
					if json.Unmarshal(full, &body) == nil {
						compTok = body.Usage.CompletionTokens
					}
					isErr := firstByte.IsZero()
					var ttftMs float64
					if !firstByte.IsZero() {
						ttftMs = firstByte.Sub(reqStart).Seconds() * 1000
					}
					mu.Lock()
					samples = append(samples, sample{ttftMs: ttftMs, totalMs: total.Sub(reqStart).Seconds() * 1000, compTok: compTok, isErr: isErr})
					mu.Unlock()
				} else {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					mu.Lock(); samples = append(samples, sample{isErr: true}); mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	// 聚合
	rep := &Report{
		Endpoint: cfg.Endpoint, Model: cfg.Model, Concurrency: cfg.Concurrency,
		DurationS: b.NowFn().Sub(start).Seconds(),
	}
	var ttfts, totals []float64
	var ttftSum, totalSum float64
	var compTotal int64
	for _, s := range samples {
		rep.Requests++
		if s.isErr {
			rep.Errors++
			continue
		}
		ttfts = append(ttfts, s.ttftMs)
		totals = append(totals, s.totalMs)
		ttftSum += s.ttftMs
		totalSum += s.totalMs
		compTotal += s.compTok
	}
	if rep.Requests > 0 {
		rep.ErrorPct = float64(rep.Errors) / float64(rep.Requests) * 100
	}
	if rep.DurationS > 0 {
		rep.TokensPerS = float64(compTotal) / rep.DurationS
	}
	sort.Float64s(ttfts)
	sort.Float64s(totals)
	rep.TTFTAvgMs = avg(ttftSum, len(ttfts))
	rep.TTFTP99Ms = pct(ttfts, 0.99)
	rep.TotalAvgMs = avg(totalSum, len(totals))
	rep.TotalP99Ms = pct(totals, 0.99)
	return rep, nil
}

func avg(sum float64, n int) float64 {
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

func pct(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(q * float64(len(sorted)-1))
	return sorted[idx]
}
