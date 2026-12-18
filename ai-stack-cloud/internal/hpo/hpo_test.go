package hpo

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// hpo_test.go：F-H-01/02/03 验收——sweep 展开、命令渲染、评测驱动排序、LoRA 模板。

func newStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "hpo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Grid 笛卡尔积：3×3×2×2=36 组、参数顺序确定性。
func TestExpandGrid(t *testing.T) {
	grid := map[string][]string{
		"lr":    {"1e-4", "2e-4", "5e-4"},
		"rank":  {"8", "16", "32"},
		"epoch": {"2", "3"},
		"lora":  {"a", "b"},
	}
	trials := ExpandGrid(grid)
	if len(trials) != 36 {
		t.Fatalf("3×3×2×2 应 36 组: %d", len(trials))
	}
	// 确定性：两次展开结果一致
	t2 := ExpandGrid(grid)
	if len(trials) != len(t2) || trials[0]["lr"] != t2[0]["lr"] || trials[35]["rank"] != t2[35]["rank"] {
		t.Fatal("两次展开应一致（参数名排序保证）")
	}
}

// 命令模板渲染。
func TestRenderCommand(t *testing.T) {
	cmd := RenderCommand("train --lr {lr} --rank {rank}", map[string]string{"lr": "1e-4", "rank": "16"})
	if cmd != "train --lr 1e-4 --rank 16" {
		t.Fatalf("渲染错: %s", cmd)
	}
}

// 模板创建 sweep：med-small 36 组全展开、command 用模板默认。
func TestCreateWithTemplate(t *testing.T) {
	s := newStore(t)
	sw, err := s.Create(SweepSpecYAML{Image: "test-image",
		Name: "med-sweep", Project: "p1", BaseModel: "qwen@v1", Dataset: "med-qa@v2",
		Template: "med-small",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sw.Trials) != 36 {
		t.Fatalf("med-small 模板应 36 组: %d", len(sw.Trials))
	}
	if sw.Backend != "grid" || sw.Status != "running" {
		t.Fatalf("默认字段错: %+v", sw)
	}
	// TrialJobs：每组一个 train 子任务 spec
	jobs := sw.TrialJobs()
	if len(jobs) != 36 {
		t.Fatalf("子任务应 36: %d", len(jobs))
	}
	if jobs[0].JobYAML["kind"] != "train" || jobs[0].JobYAML["dataset"] != "med-qa@v2" {
		t.Fatalf("子任务 spec 错: %+v", jobs[0].JobYAML)
	}
	cmd := jobs[0].JobYAML["command"].(string)
	if !strings.Contains(cmd, "--lora-rank") || !strings.Contains(cmd, "$PIME_DATASET_PATH") {
		t.Fatalf("命令应含 LoRA 参数与数据集路径: %s", cmd)
	}
}

// 自定义 grid sweep + UpdateTrial 生命周期 + 全终态自动 done。
func TestCreateGridAndLifecycle(t *testing.T) {
	s := newStore(t)
	sw, err := s.Create(SweepSpecYAML{Image: "test-image",
		Name: "g1", Project: "p", BaseModel: "m@v1",
		Grid:    map[string][]string{"lr": {"1e-4", "2e-4"}, "rank": {"8", "16"}},
		Command: "train --lr {lr} --rank {rank}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sw.Trials) != 4 {
		t.Fatalf("2×2 应 4 组: %d", len(sw.Trials))
	}
	// 子任务提交回填 JobID
	for i := range sw.Trials {
		if err := s.UpdateTrial(sw.ID, i, TrialSpec{JobID: "job-" + string(rune('a'+i)), Status: "running"}); err != nil {
			t.Fatal(err)
		}
	}
	// 完成两组（带评测分）
	if err := s.UpdateTrial(sw.ID, 0, TrialSpec{Status: "done", PassRate: 72.5, AvgScore: 3.8}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTrial(sw.ID, 1, TrialSpec{Status: "done", PassRate: 85.0, AvgScore: 4.2}); err != nil {
		t.Fatal(err)
	}
	// 剩余失败
	if err := s.UpdateTrial(sw.ID, 2, TrialSpec{Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTrial(sw.ID, 3, TrialSpec{Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	sw2, _ := s.Get(sw.ID)
	if sw2.Status != "done" {
		t.Fatalf("全终态应自动 done: %s", sw2.Status)
	}
	// 报告排序：done 在前 pass_rate 降序，Best = 85.0 组
	rep := BuildReport(sw2)
	if rep.Best == nil || rep.Best.PassRate != 85.0 {
		t.Fatalf("Best 应 pass_rate 85 组: %+v", rep.Best)
	}
	if rep.Ranking[0].Index != 1 {
		t.Fatalf("排序首位应 trial#1: %d", rep.Ranking[0].Index)
	}
}

// 全失败 sweep：无 Best + Note。
func TestReportAllFailed(t *testing.T) {
	s := newStore(t)
	sw, _ := s.Create(SweepSpecYAML{Image: "test-image",Name: "f", Project: "p", BaseModel: "m@v1", Grid: map[string][]string{"lr": {"1e-4"}}})
	_ = s.UpdateTrial(sw.ID, 0, TrialSpec{Status: "failed"})
	sw2, _ := s.Get(sw.ID)
	rep := BuildReport(sw2)
	if rep.Best != nil || !strings.Contains(rep.Note, "无成功试验") {
		t.Fatalf("全失败应无 Best: %+v", rep)
	}
}

// 校验：非法 backend、超界 trials、无搜索空间、未知模板。
func TestCreateValidations(t *testing.T) {
	s := newStore(t)
	if _, err := s.Create(SweepSpecYAML{Image: "test-image",Name: "x", Project: "p", BaseModel: "m", Backend: "hyperband"}); err == nil {
		t.Fatal("非法 backend 应拒绝")
	}
	if _, err := s.Create(SweepSpecYAML{Image: "test-image",Name: "x", Project: "p", BaseModel: "m"}); err == nil {
		t.Fatal("无 template/grid 应拒绝")
	}
	if _, err := s.Create(SweepSpecYAML{Image: "test-image",Name: "x", Project: "p", BaseModel: "m", Template: "unknown-tpl"}); err == nil {
		t.Fatal("未知模板应拒绝")
	}
	// 65 组超界
	big := map[string][]string{"p": {}}
	for i := 0; i < 7; i++ {
		big[string(rune('a'+i))] = []string{"1", "2", "3"} // 3^7=2187 > 64
	}
	if _, err := s.Create(SweepSpecYAML{Image: "test-image",Name: "x", Project: "p", BaseModel: "m", Grid: big}); err == nil {
		t.Fatal("超 64 组应拒绝")
	}
}

// 输出隔离（12-19 sweep-med3 模板缺陷修复）：{trial_dir} 占位按 trial 渲染，
// 各 trial 命令写独立目录（容器隔离 + 占位注入双层保障）。
func TestTrialJobsOutputIsolation(t *testing.T) {
	sw := &Sweep{
		ID: 1, Name: "sw-iso", Project: "demo", BaseModel: "qwen@v1", Dataset: "ds@v1",
		Backend: "grid", Status: "running",
		Trials: []TrialSpec{
			{Index: 0, Params: map[string]string{"lr": "1e-4", "rank": "16", "_command_template": "train --lr {lr} --rank {rank} --out {trial_dir}"}},
			{Index: 1, Params: map[string]string{"lr": "2e-4", "rank": "32"}},
		},
	}
	tjs := sw.TrialJobs()
	if len(tjs) != 2 {
		t.Fatalf("应 2 trial jobs，得到 %d", len(tjs))
	}
	for i, tj := range tjs {
		cmd := tj.JobYAML["command"].(string)
		if !strings.Contains(cmd, fmt.Sprintf("out-t%d", i)) {
			t.Errorf("trial %d 命令应含独立输出目录 out-t%d: %s", i, i, cmd)
		}
	}
	// 两 trial 输出目录互不相同
	c0 := tjs[0].JobYAML["command"].(string)
	c1 := tjs[1].JobYAML["command"].(string)
	if strings.Contains(c0, "out-t1") || strings.Contains(c1, "out-t0") {
		t.Error("trial 输出目录互串")
	}
}
