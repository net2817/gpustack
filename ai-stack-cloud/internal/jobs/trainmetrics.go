package jobs

// trainmetrics.go：F-T-05 训练指标上报（N4，P1）+ F-T-02 训练容错策略面。
//
// F-T-05：训练容器把 steps/loss/吞吐 写到约定 JSONL（/workspace/train_metrics.jsonl），
// platform 侧周期 tail → monitor 时序（train.loss/<job> 等三序列）→ 训练任务页曲线
// 60s 级刷新。采集与训练框架无关（torchrun/DeepSpeed/verl 都能写 JSONL）。
//
// F-T-02：checkpoint 策略字段 + 断点续训（PIME_RESUME_FROM 注入最近 checkpoint）+
// 故障节点剔除重排（FilterNodes）。验收「杀节点 ≤10min 续训」完整闭环需 GPU 真机，
// 本文件交付策略面与数据通路，真机联测列 GPU 窗口。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// TrainMetricsSpec 训练容错/指标策略（Spec.TrainMetrics 内联段）。
type TrainMetricsSpec struct {
	// F-T-02 checkpoint 策略
	CheckpointSteps int    `yaml:"checkpoint_steps" json:"checkpoint_steps,omitempty"` // 每 N step 存（0=框架默认）
	CheckpointDir   string `yaml:"checkpoint_dir" json:"checkpoint_dir,omitempty"`     // 默认 /workspace/checkpoints
	AutoResume      bool   `yaml:"auto_resume" json:"auto_resume,omitempty"`           // 重启自动续训
	// F-T-06 拓扑域字段面（P2 先落声明与校验）
	TopologyDomain string   `yaml:"topology_domain" json:"topology_domain,omitempty"`
	ExcludeNodes   []string `yaml:"exclude_nodes" json:"exclude_nodes,omitempty"`
}

// MetricsSample 训练指标 JSONL 行。
type MetricsSample struct {
	Step       int64   `json:"step"`
	Loss       float64 `json:"loss,omitempty"`
	TokensPerS float64 `json:"tokens_per_s,omitempty"`
	GPUUtil    float64 `json:"gpu_util,omitempty"`
	LR         float64 `json:"lr,omitempty"`
	TS         string  `json:"ts,omitempty"`
}

// MetricsEnvFor 训练任务环境变量（F-T-05/F-T-02 数据通路；launcher EnvFor 合并）：
//
//	PIME_TRAIN_METRICS_PATH —— 训练框架 append JSONL（平台 60s 采集）
//	PIME_CHECKPOINT_DIR / PIME_CHECKPOINT_STEPS —— checkpoint 策略
//	PIME_RESUME_FROM —— AutoResume 且最近 checkpoint 存在时注入（续训）
func MetricsEnvFor(spec *Spec, jobID string) map[string]string {
	env := map[string]string{
		"PIME_TRAIN_METRICS_PATH": "/workspace/train_metrics.jsonl",
	}
	tm := spec.TrainMetrics
	if tm == nil {
		return env
	}
	ckptDir := tm.CheckpointDir
	if ckptDir == "" {
		ckptDir = "/workspace/checkpoints"
	}
	env["PIME_CHECKPOINT_DIR"] = ckptDir
	if tm.CheckpointSteps > 0 {
		env["PIME_CHECKPOINT_STEPS"] = fmt.Sprint(tm.CheckpointSteps)
	}
	if tm.AutoResume {
		// 最近 checkpoint：训练命令维护 <ckptDir>/latest 指针；存在即注入
		if _, err := os.Stat(ckptDir + "/latest"); err == nil {
			env["PIME_RESUME_FROM"] = ckptDir + "/latest"
		}
	}
	return env
}

// TailMetrics 读 JSONL 尾部 maxLines 行（缺失文件=空；坏行跳过）。
func TailMetrics(path string, maxLines int) ([]MetricsSample, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var all []MetricsSample
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var s MetricsSample
		if json.Unmarshal([]byte(line), &s) == nil {
			all = append(all, s)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if maxLines > 0 && len(all) > maxLines {
		all = all[len(all)-maxLines:]
	}
	return all, nil
}

// FilterNodes F-T-02/F-T-06：故障节点剔除重排（AssignNodes 注入侧调用）。
func FilterNodes(cands []string, exclude []string) []string {
	if len(exclude) == 0 {
		return cands
	}
	ex := map[string]bool{}
	for _, n := range exclude {
		ex[n] = true
	}
	out := make([]string, 0, len(cands))
	for _, n := range cands {
		if !ex[n] {
			out = append(out, n)
		}
	}
	return out
}

// ValidateTopology F-T-06 拓扑域校验（14 卡规模：字段+跨域告警面）。
// nodeDomains: 节点 → 实际拓扑域；与声明不一致的节点 → 告警文本列表。
func ValidateTopology(domain string, nodeDomains map[string]string) []string {
	if domain == "" {
		return nil
	}
	var warns []string
	for node, nd := range nodeDomains {
		if nd != "" && nd != domain {
			warns = append(warns, fmt.Sprintf("节点 %s 拓扑域 %s ≠ 声明 %s（跨域放置）", node, nd, domain))
		}
	}
	return warns
}

// MetricPoints 把样本转 monitor 时序点（series= train.loss/<jobID> 等；
// Point 形状与 monitor.Point 对齐但用 interface{} 解耦——装配层断言转换）。
func MetricPoints(jobID string, samples []MetricsSample) []map[string]any {
	if len(samples) == 0 {
		return nil
	}
	last := samples[len(samples)-1]
	now := time.Now().UTC().Format(time.RFC3339)
	pts := []map[string]any{
		{"series": "train.loss/" + jobID, "value": last.Loss, "ts": now},
	}
	if last.TokensPerS > 0 {
		pts = append(pts, map[string]any{"series": "train.throughput/" + jobID, "value": last.TokensPerS, "ts": now})
	}
	if last.GPUUtil > 0 {
		pts = append(pts, map[string]any{"series": "train.gpu_util/" + jobID, "value": last.GPUUtil, "ts": now})
	}
	return pts
}

// MetricsCollector 训练指标采集接口（server 装配注入 monitor.Store；
// jobs 包不直接 import monitor——避免包耦合）。
type MetricsCollector interface {
	IngestTrainMetrics(jobID string, samples []MetricsSample) error
}

// CollectOnce 单轮采集：读 metricsPath 尾部 → 注入的 Collector（nil=只读不推）。
// 返回样本数。server ticker（60s）周期调用——loss 曲线 60s 级刷新。
func CollectOnce(jobID, metricsPath string, col MetricsCollector) (int, error) {
	samples, err := TailMetrics(metricsPath, 200)
	if err != nil {
		return 0, err
	}
	if len(samples) == 0 || col == nil {
		return len(samples), nil
	}
	if err := col.IngestTrainMetrics(jobID, samples); err != nil {
		return 0, err
	}
	return len(samples), nil
}

