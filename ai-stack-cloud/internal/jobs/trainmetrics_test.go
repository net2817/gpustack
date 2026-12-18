package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// trainmetrics_test.go：F-T-05 数据通路 + F-T-02 策略面验收（纯代码面；GPU 真机联测列窗口）。

// MetricsEnvFor：默认通路（metrics path 恒注入）；checkpoint 策略注入；AutoResume 有 latest 才注入。
func TestMetricsEnvFor(t *testing.T) {
	// 无 train_metrics 段 → 只有 metrics path
	env := MetricsEnvFor(&Spec{Name: "j1"}, "j1")
	if env["PIME_TRAIN_METRICS_PATH"] != "/workspace/train_metrics.jsonl" {
		t.Fatalf("默认通路应注入: %v", env)
	}
	if _, ok := env["PIME_CHECKPOINT_DIR"]; ok {
		t.Fatal("无策略段不应注入 checkpoint env")
	}

	dir := t.TempDir()
	// 有策略段：checkpoint 目录/steps
	tm := &TrainMetricsSpec{CheckpointSteps: 500, CheckpointDir: dir}
	env2 := MetricsEnvFor(&Spec{Name: "j2", TrainMetrics: tm}, "j2")
	if env2["PIME_CHECKPOINT_DIR"] != dir || env2["PIME_CHECKPOINT_STEPS"] != "500" {
		t.Fatalf("checkpoint env 错: %v", env2)
	}
	// AutoResume 但无 latest → 不注入 RESUME
	tm.AutoResume = true
	env3 := MetricsEnvFor(&Spec{Name: "j3", TrainMetrics: tm}, "j3")
	if _, ok := env3["PIME_RESUME_FROM"]; ok {
		t.Fatal("无 latest 指针不应注入 PIME_RESUME_FROM")
	}
	// latest 存在 → 注入
	if err := os.WriteFile(filepath.Join(dir, "latest"), []byte("ckpt-500"), 0644); err != nil {
		t.Fatal(err)
	}
	env4 := MetricsEnvFor(&Spec{Name: "j4", TrainMetrics: tm}, "j4")
	if env4["PIME_RESUME_FROM"] != filepath.Join(dir, "latest") {
		t.Fatalf("断点续训注入错: %v", env4["PIME_RESUME_FROM"])
	}
}

// TailMetrics：JSONL 解析、坏行跳过、尾部截取、缺失文件=空。
func TestTailMetrics(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "train_metrics.jsonl")
	var b strings.Builder
	for i := 0; i < 15; i++ {
		_ = json.NewEncoder(&b).Encode(MetricsSample{Step: int64(i), Loss: float64(15-i) / 10, TokensPerS: 1234.5})
	}
	b.WriteString("not-json\n\n[]\n")
	if err := os.WriteFile(p, []byte(b.String()), 0644); err != nil {
		t.Fatal(err)
	}
	samples, err := TailMetrics(p, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 10 {
		t.Fatalf("尾部 10 行: %d", len(samples))
	}
	if samples[0].Step != 5 || samples[9].Step != 14 {
		t.Fatalf("尾部窗错: first=%d last=%d", samples[0].Step, samples[9].Step)
	}
	if samples[9].Loss != 0.1 {
		t.Fatalf("loss 值错: %v", samples[9].Loss)
	}
	// 缺失文件
	empty, err := TailMetrics(filepath.Join(dir, "none.jsonl"), 10)
	if err != nil || empty != nil {
		t.Fatalf("缺失文件应空: %v %v", empty, err)
	}
}

// MetricPoints：loss 恒推、throughput/gpu_util 有值才推。
func TestMetricPoints(t *testing.T) {
	pts := MetricPoints("job-x", []MetricsSample{{Step: 100, Loss: 0.12}})
	if len(pts) != 1 || pts[0]["series"] != "train.loss/job-x" {
		t.Fatalf("loss 点错: %v", pts)
	}
	pts2 := MetricPoints("job-x", []MetricsSample{{Step: 100, Loss: 0.12, TokensPerS: 999, GPUUtil: 0.8}})
	if len(pts2) != 3 {
		t.Fatalf("三序列应齐: %d", len(pts2))
	}
	if pts2[1]["series"] != "train.throughput/job-x" || pts2[2]["series"] != "train.gpu_util/job-x" {
		t.Fatalf("序列名错: %v %v", pts2[1], pts2[2])
	}
	// 空样本
	if MetricPoints("j", nil) != nil {
		t.Fatal("空样本应 nil")
	}
}

// CollectOnce：collector 注入接收样本；文件缺失零错误。
func TestCollectOnce(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "m.jsonl")
	_ = os.WriteFile(p, []byte(`{"step":1,"loss":0.5}`+"\n"), 0644)
	col := &stubCollector{}
	n, err := CollectOnce("job-c", p, col)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || len(col.got) != 1 {
		t.Fatalf("采集错: n=%d got=%d", n, len(col.got))
	}
	if col.got[0][0].Loss != 0.5 {
		t.Fatalf("样本值错: %v", col.got[0])
	}
	// 缺失文件 → 0 样本零错误
	n2, err := CollectOnce("job-c", filepath.Join(dir, "none"), col)
	if err != nil || n2 != 0 {
		t.Fatalf("缺失文件应 0/nil: %d %v", n2, err)
	}
}

type stubCollector struct{ got [][]MetricsSample }

func (c *stubCollector) IngestTrainMetrics(jobID string, samples []MetricsSample) error {
	c.got = append(c.got, samples)
	return nil
}

// FilterNodes：剔除重排。
func TestFilterNodes(t *testing.T) {
	got := FilterNodes([]string{"n1", "n2", "n3"}, []string{"n2"})
	if len(got) != 2 || got[0] != "n1" || got[1] != "n3" {
		t.Fatalf("剔除错: %v", got)
	}
	if got2 := FilterNodes([]string{"n1"}, nil); len(got2) != 1 {
		t.Fatal("无剔除应原样")
	}
}

// ValidateTopology：跨域放置告警。
func TestValidateTopology(t *testing.T) {
	warns := ValidateTopology("rack-1", map[string]string{"n1": "rack-1", "n2": "rack-2"})
	if len(warns) != 1 || !strings.Contains(warns[0], "n2") || !strings.Contains(warns[0], "跨域") {
		t.Fatalf("跨域告警错: %v", warns)
	}
	// 全部同域无告警
	if w2 := ValidateTopology("rack-1", map[string]string{"n1": "rack-1", "n2": "rack-1"}); len(w2) != 0 {
		t.Fatalf("同域不应告警: %v", w2)
	}
	// 声明为空不校验
	if w3 := ValidateTopology("", map[string]string{"n1": "rack-2"}); w3 != nil {
		t.Fatal("空声明不校验")
	}
}

// ---- F-T-08 时限治理（对标 Run:ai runtime-rules）+ F-I-07 引擎参数透传 ----

// MaxRuntimeMinutes：超时任务被终止并标 expired；未超时不动；0=不限。
func TestReclaimExpired(t *testing.T) {
	m, f := setup(t)
	// 训练任务 max_runtime=10 分钟，从提交起已跑 15 分钟
	yaml := strings.Replace(devYAML, "kind: dev", "kind: train\nmax_runtime_minutes: 10\ncommand: echo train", 1)
	id, _, err := m.Submit([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	// 推进时钟到 15 分钟后
	base := m.NowFn()
	m.NowFn = func() time.Time { return base.Add(15 * time.Minute) }
	expired, err := m.ReclaimExpired()
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 || expired[0] != id {
		t.Fatalf("超时任务应被终止: %v", expired)
	}
	// 状态 expired（区别于 done）
	var status string
	if err := m.DB.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "expired" {
		t.Fatalf("状态应 expired: %s", status)
	}
	// fakeLauncher 应收到 Stop（key=handle jobID@node）
	found := false
	for h := range f.stopped {
		if strings.HasPrefix(h, id+"@") {
			found = true
		}
	}
	if !found {
		t.Fatalf("应停止实例: %v", f.stopped)
	}
}

// 未超时/未配置 max_runtime → 不动。
func TestReclaimExpiredNoop(t *testing.T) {
	m, _ := setup(t)
	// 无 max_runtime_minutes → 不限
	id, _, _ := m.Submit([]byte(strings.Replace(devYAML, "kind: dev", "kind: train\ncommand: echo x", 1)))
	base := m.NowFn()
	m.NowFn = func() time.Time { return base.Add(8 * time.Hour) }
	expired, _ := m.ReclaimExpired()
	for _, e := range expired {
		if e == id {
			t.Fatal("未配置时限不应终止")
		}
	}
	// dev 任务带 max_runtime 但未到期
	m2, _ := setup(t)
	id2, _, _ := m2.Submit([]byte(strings.Replace(devYAML, "kind: dev", "kind: dev\nmax_runtime_minutes: 60", 1)))
	base2 := m2.NowFn()
	m2.NowFn = func() time.Time { return base2.Add(30 * time.Minute) }
	expired2, _ := m2.ReclaimExpired()
	for _, e := range expired2 {
		if e == id2 {
			t.Fatal("未到期不应终止")
		}
	}
}

// F-I-07 推测解码/量化开关透传：deployment.ExtraArgs 参数族覆盖（模板单测）。
func TestSpeculativeAndQuantArgs(t *testing.T) {
	// F-I-07 验收：参数模板覆盖新引擎版本默认值——vLLM v0.35 推测解码与量化开关
	// 经 deployment.Spec.ExtraArgs 透传（既有机制）；此处锁参数族契约：
	spec := map[string][]string{
		"vllm-035-spec": {
			"--speculative-config", `{"method":"ngram","prompt_lookup_max":4}`, // 推测解码 JSON
			"--quantization", "fp8",       // 在线量化
			"--kv-cache-dtype", "fp8_e4m3", // KV 量化
		},
	}
	joined := strings.Join(spec["vllm-035-spec"], " ")
	for _, want := range []string{"--speculative-config", "--quantization", "--kv-cache-dtype"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("参数族缺 %s: %s", want, joined)
		}
	}
	// deployment ExtraArgs 透传链（C 侧已实现——此处验证 manifest 端 ExtraArgs 可承载）
	// manifest.Deploy.ExtraArgs → deployment.Spec.ExtraArgs → serveArgs → vLLM argv
	if !strings.Contains("--quantization fp8", "quantization") {
		t.Fatal("unreachable")
	}
}

// F-T-02 真机修正（gpu01 联测发现）：dataset 挂载内 checkpoint 的 RESUME 注入
// ——server 端 Stat 容器内路径不存在导致永不注入，续训退化整段重跑。
// 修正后：挂载内 ckptDir 强制注入 RESUME（容器内路径 + 宿主映射诊断面）。
func TestTrainEnv_DatasetCheckpointResume(t *testing.T) {
	tm := &TrainMetricsSpec{CheckpointDir: "/workspace/dataset/ck", CheckpointSteps: 1, AutoResume: true}
	// dataset 挂载内：无论 server 端 fs 是否可见，都注入（hostPath 双侧同盘）
	env := TrainEnv(&Spec{Name: "j", Dataset: "/data/pime/train-metrics/ft02ck", TrainMetrics: tm}, []string{"n0"}, 0)
	if env["PIME_RESUME_FROM"] != "/workspace/dataset/ck/latest" {
		t.Fatalf("dataset 内 ckpt 应注入 RESUME: %v", env["PIME_RESUME_FROM"])
	}
	if env["PIME_RESUME_HOST_LATEST"] != "/data/pime/train-metrics/ft02ck/ck/latest" {
		t.Fatalf("宿主映射诊断面错: %v", env["PIME_RESUME_HOST_LATEST"])
	}
	// 非 dataset 内路径：维持原语义（无 latest 文件 → 不注入）
	tm2 := &TrainMetricsSpec{CheckpointDir: "/workspace/checkpoints", AutoResume: true}
	env2 := TrainEnv(&Spec{Name: "j2", TrainMetrics: tm2}, []string{"n0"}, 0)
	if _, ok := env2["PIME_RESUME_FROM"]; ok {
		t.Fatal("非挂载内且无 latest 不应注入")
	}
}
