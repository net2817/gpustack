// evalloop.go：F-OB-03 评测-监控闭环后半（server 装配层）。
//
// 周期闭环（默认 6h；PIME_EVAL_LOOP_HOURS 可配，0=关闭）：
//  1. 线上采样回流：drift.SampleAndRecord 从 request_traces 按采样率抽取最近
//     成功请求 → 生成数据集（evals.Dataset JSONL；prompt 脱敏可配）
//  2. 在线评测：evals.Runner 对 evalCfg.Model 跑 LLM-as-Judge（无 judge 配置
//     时回退精确/包含匹配——线上回放无期望值，精确匹配恒不过，此模式下
//     只产出延迟与样本数指标，pass_rate 不进面板避免误导）
//  3. pass_rate 进 monitor 时序（series=eval.pass_rate/<model>）→ 漂移检测
//     与阈值告警天然接管（[drift] 系列规则复用）
//
// 血缘：evals.dataset 首行带 {"_meta":{"source":"online","sampled":N,"rate":R,
// "ts":...}}——评测集版本与线上采样血缘可查（F-OB-03 验收）。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ai-stack-cloud/internal/drift"
	"ai-stack-cloud/internal/evals"
	"ai-stack-cloud/internal/monitor"
)

// evalLoopConfig 在线评测闭环参数。
type evalLoopConfig struct {
	Model      string  // 被评测的线上模型（served-model-name）
	Rate       float64 // 采样率（0-1）
	Limit      int     // 每轮最多回放条数（默认 50）
	Hours      int     // 周期小时（默认 6；0=关闭）
	MaskPrompt bool    // prompt 脱敏
}

// startEvalLoop 启动在线评测闭环 goroutine（cfg.Model 空或 Hours=0 时不启动）。
// 返回启动与否（供日志）。
func startEvalLoop(cfg evalLoopConfig, evStore *evals.Store, runner *evals.Runner,
	evalCfg evals.Config, mon *monitor.Store, logf func(string, ...any)) bool {
	if cfg.Model == "" || cfg.Hours <= 0 {
		return false
	}
	if cfg.Rate <= 0 {
		cfg.Rate = 0.1
	}
	if cfg.Limit <= 0 {
		cfg.Limit = 50
	}
	go func() {
		tk := time.NewTicker(time.Duration(cfg.Hours) * time.Hour)
		defer tk.Stop()
		for range tk.C {
			runOnlineEval(cfg, evStore, runner, evalCfg, mon, logf)
		}
	}()
	return true
}

// runOnlineEval 单轮闭环：采样 → 建评测 → 跑 → pass_rate 进时序。
func runOnlineEval(cfg evalLoopConfig, evStore *evals.Store, runner *evals.Runner,
	evalCfg evals.Config, mon *monitor.Store, logf func(string, ...any)) {
	// 1. 采样回流
	jsonl, n, err := drift.SampleAndRecord(evStore.DB, cfg.Model, cfg.Rate, cfg.Limit, time.Now(), cfg.MaskPrompt)
	if err != nil {
		logf("[evalloop] 采样失败: %v", err)
		return
	}
	if n == 0 {
		logf("[evalloop] %s 无可采样线上请求，本轮跳过", cfg.Model)
		return
	}
	// 血缘首行
	meta := fmt.Sprintf(`{"_meta":{"source":"online","sampled":%d,"rate":%.2f,"ts":%q}}`,
		n, cfg.Rate, time.Now().UTC().Format(time.RFC3339))
	full := meta + "\n" + jsonl

	// 2. 建评测并执行（同步——ticker 独立 goroutine，不阻塞别的循环）
	ds := evals.Dataset{}
	if err := json.Unmarshal([]byte(parseDatasetJSON(full)), &ds); err != nil {
		logf("[evalloop] 数据集解析失败: %v", err)
		return
	}
	id, err := evStore.Create(cfg.Model, ds)
	if err != nil {
		logf("[evalloop] 建评测失败: %v", err)
		return
	}
	logf("[evalloop] 在线评测 #%d 启动（model=%s 采样=%d rate=%.2f）", id, cfg.Model, n, cfg.Rate)
	res, err := runner.Run(context.Background(), id, evStore, evals.Config{
		Endpoint: evalCfg.Endpoint, APIKey: evalCfg.APIKey, Model: cfg.Model,
		JudgeEndpoint: evalCfg.JudgeEndpoint, JudgeModel: evalCfg.JudgeModel,
		Concurrency: 2,
	}, ds)
	if err != nil {
		logf("[evalloop] 评测 #%d 失败: %v", id, err)
		_ = evStore.SetStatus(id, evals.StatusFailed)
		return
	}
	logf("[evalloop] 评测 #%d 完成: pass_rate=%.1f%% judged=%d/%d",
		id, res.PassRate, res.Judged, res.Total)

	// 3. pass_rate 进 monitor 时序（judge 模式下才可信；无 judge 时只记延迟）
	if mon != nil && res.Judged > 0 {
		_, _ = mon.Ingest([]monitor.Point{{
			TS: time.Now(), Series: "eval.pass_rate/" + cfg.Model, Value: res.PassRate,
			Tags: map[string]string{"model": cfg.Model, "eval_id": fmt.Sprint(id)},
		}}, nil)
	}
}

// parseDatasetJSON 把「meta 行 + JSONL」转成 evals.Dataset 的 JSON（{"cases":[...]}）。
func parseDatasetJSON(full string) string {
	var cases []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(full), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row map[string]any
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		// meta 行与无 prompt 行跳过（血缘在日志与 evals 原文留痕）
		if _, hasPrompt := row["prompt"]; !hasPrompt {
			continue
		}
		cases = append(cases, row)
	}
	b, _ := json.Marshal(map[string]any{"cases": cases})
	return string(b)
}
