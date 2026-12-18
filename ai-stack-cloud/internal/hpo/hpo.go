// Package hpo 实现超参搜索任务（PRD F-H-01/02/03，N4，P1）。
//
// 定位（PRD 张力 T2 处置）：**不自研 HPO 算法**——外置 Optuna/Ray Tune 后端适配，
// 平台只管资源（每组 = 一个 train 任务排队调度）与结果归档。
//
// Sweep 语义：
//   - SweepSpec：网格/随机搜索空间（LoRA 超参：lr/rank/epoch/target_modules 档位），
//     每组组合生成一个 train 子任务（spec.Command 由模板+组参数渲染）
//   - 排队调度：子任务走既有公平队列（配额/抢占语义不变）
//   - 结果归档：每组完成（done/failed）记录；评测驱动（F-H-02）：成功组自动跑
//     evals，pass_rate/avg_score 进 sweep 报告排序选优
//   - LoRA 超参模板（F-H-03）：内置医疗小语料默认档位，一键创建 sweep
//
// 后端适配位：SearchBackend 接口（Grid 内置；Optuna/Ray Tune 外部实现列窗口）。
package hpo

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Sweep 超参搜索任务。
type Sweep struct {
	ID        int64       `json:"id"`
	Name      string      `json:"name"`
	Project   string      `json:"project"`
	BaseModel string      `json:"base_model"` // 基模 name@version
	Dataset   string      `json:"dataset"`    // 数据集 name@version（F-T-04 血缘联动）
	Image     string      `json:"image,omitempty"` // trial 容器镜像（jobs.Spec 必填透传）
	GPUs      int         `json:"gpus"`            // 每 trial 卡数（0=CPU 联测）
	Backend   string      `json:"backend"`    // grid（内置）| optuna | raytune
	Status    string      `json:"status"`     // running / done / aborted
	Trials    []TrialSpec `json:"trials"`     // 试验组（grid 展开或后端建议）
	Template  string      `json:"template"`   // LoRA 模板名（F-H-03）
	CreatedAt string      `json:"created_at"`
	UpdatedAt string      `json:"updated_at"`
}

// TrialSpec 单试验组（一组超参 = 一个子任务）。
type TrialSpec struct {
	Index      int               `json:"index"`                 // 组号
	Params     map[string]string `json:"params"`                // 超参（lr/rank/epoch/...）
	JobID      string            `json:"job_id,omitempty"`      // 子任务 ID（提交后回填）
	Status     string            `json:"status"`                // pending / running / done / failed
	PassRate   float64           `json:"pass_rate"`             // F-H-02 评测驱动（-1=未评测）
	AvgScore   float64           `json:"avg_score"`             // judge 平均分
	ResultJSON string            `json:"result_json,omitempty"` // 训练产物引用
}

// SweepSpecYAML sweep 提交 YAML（内联 trials 或模板展开）。
type SweepSpecYAML struct {
	Name      string `yaml:"name" json:"name"`
	Project   string `yaml:"project" json:"project"`
	BaseModel string `yaml:"base_model" json:"base_model"`
	Dataset   string `yaml:"dataset" json:"dataset"`
	Image     string `yaml:"image" json:"image"`     // trial 容器镜像（jobs.Spec 必填）
	GPUs      int    `yaml:"gpus" json:"gpus"`       // 每 trial 卡数（0=CPU 联测）
	Backend   string `yaml:"backend" json:"backend"`   // grid | optuna | raytune
	Template  string `yaml:"template" json:"template"` // LoRA 档位模板名（空=自定义 trials）
	// Grid 网格空间：每参数的档位列表（笛卡尔积展开为 trials）
	Grid map[string][]string `yaml:"grid,omitempty" json:"grid,omitempty"`
	// Command 模板：{lr}/{rank}/{epoch}/{target_modules} 占位由组参数渲染
	Command string `yaml:"command" json:"command"`
}

// LoRATemplates F-H-03 内置档位模板（医疗小语料默认值）。
// 每模板 = 参数名 → 档位列表（grid 展开）+ 推荐命令模板。
var LoRATemplates = map[string]LoRATemplate{
	"med-small": {
		Description: "医疗小语料 LoRA（保守：小 rank 短 epoch 防过拟合）",
		Grid: map[string][]string{
			"lr":             {"1e-4", "2e-4", "5e-4"},
			"rank":           {"8", "16", "32"},
			"epoch":          {"2", "3"},
			"target_modules": {"q_proj,v_proj", "q_proj,k_proj,v_proj,o_proj"},
		},
		Command: "torchrun train_lora.py --lr {lr} --lora-rank {rank} --epochs {epoch} --target-modules {target_modules} --data $PIME_DATASET_PATH --out $PIME_CHECKPOINT_DIR",
	},
	"med-large": {
		Description: "医疗大数据集 LoRA（宽 rank，长 epoch）",
		Grid: map[string][]string{
			"lr":             {"5e-5", "1e-4", "3e-4"},
			"rank":           {"16", "32", "64"},
			"epoch":          {"3", "5"},
			"target_modules": {"q_proj,k_proj,v_proj,o_proj"},
		},
		Command: "torchrun train_lora.py --lr {lr} --lora-rank {rank} --epochs {epoch} --target-modules {target_modules} --data $PIME_DATASET_PATH --out $PIME_CHECKPOINT_DIR",
	},
}

// LoRATemplate 档位模板。
type LoRATemplate struct {
	Description string
	Grid        map[string][]string
	Command     string
}

// GetTemplate 取模板（大小写不敏感；未登记报错）。
func GetTemplate(name string) (LoRATemplate, error) {
	t, ok := LoRATemplates[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return LoRATemplate{}, fmt.Errorf("未登记的 LoRA 模板 %q（支持: med-small / med-large）", name)
	}
	return t, nil
}

// ExpandGrid 笛卡尔积展开（参数名按字母序保证 trial 顺序确定性）。
func ExpandGrid(grid map[string][]string) []map[string]string {
	if len(grid) == 0 {
		return nil
	}
	keys := make([]string, 0, len(grid))
	for k := range grid {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	trials := []map[string]string{{}}
	for _, k := range keys {
		var next []map[string]string
		for _, base := range trials {
			for _, v := range grid[k] {
				m := map[string]string{}
				for kk, vv := range base {
					m[kk] = vv
				}
				m[k] = v
				next = append(next, m)
			}
		}
		trials = next
	}
	return trials
}

// RenderCommand 命令模板渲染（{key} 占位替换）。
func RenderCommand(tpl string, params map[string]string) string {
	out := tpl
	for k, v := range params {
		out = strings.ReplaceAll(out, "{"+k+"}", v)
	}
	return out
}

// Store sweep 存储。
type Store struct{ DB *sql.DB }

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS hpo_sweeps (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL, project TEXT NOT NULL,
	base_model TEXT NOT NULL, dataset TEXT NOT NULL DEFAULT '',
	backend TEXT NOT NULL DEFAULT 'grid', status TEXT NOT NULL DEFAULT 'running',
	trials TEXT NOT NULL DEFAULT '[]', template TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL, updated_at TEXT NOT NULL
)`); err != nil {
		return nil, err
	}
	// image/gpus 列（幂等迁移；trial 容器与卡数面）
	var colImg string
	_ = db.QueryRow(`SELECT name FROM pragma_table_info('hpo_sweeps') WHERE name='image'`).Scan(&colImg)
	if colImg == "" {
		if _, err := db.Exec(`ALTER TABLE hpo_sweeps ADD COLUMN image TEXT NOT NULL DEFAULT ''`); err != nil &&
			!strings.Contains(err.Error(), "duplicate") {
			return nil, err
		}
		if _, err := db.Exec(`ALTER TABLE hpo_sweeps ADD COLUMN gpus INTEGER NOT NULL DEFAULT 1`); err != nil &&
			!strings.Contains(err.Error(), "duplicate") {
			return nil, err
		}
	}
	return &Store{DB: db}, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// Create 建 sweep（trials 展开；Backend 校验）。
func (s *Store) Create(spec SweepSpecYAML) (*Sweep, error) {
	if spec.Name == "" || spec.Project == "" || spec.BaseModel == "" {
		return nil, fmt.Errorf("name/project/base_model 必填")
	}
	if spec.Image == "" {
		return nil, fmt.Errorf("image 必填（trial 容器镜像，如 local-pime/vllm-openai:v0.18.0）")
	}
	backend := spec.Backend
	if backend == "" {
		backend = "grid"
	}
	if backend != "grid" && backend != "optuna" && backend != "raytune" {
		return nil, fmt.Errorf("backend 须 grid/optuna/raytune，收到 %q", backend)
	}
	var trials []TrialSpec
	switch {
	case spec.Template != "":
		tpl, err := GetTemplate(spec.Template)
		if err != nil {
			return nil, err
		}
		if spec.Command == "" {
			spec.Command = tpl.Command
		}
		for i, params := range ExpandGrid(tpl.Grid) {
			trials = append(trials, TrialSpec{Index: i, Params: params, Status: "pending", PassRate: -1})
		}
	case len(spec.Grid) > 0:
		for i, params := range ExpandGrid(spec.Grid) {
			if i == 0 {
				params["_command_template"] = spec.Command
			}
			trials = append(trials, TrialSpec{Index: i, Params: params, Status: "pending", PassRate: -1})
		}
	default:
		return nil, fmt.Errorf("template 或 grid 必填（无搜索空间）")
	}
	if len(trials) == 0 || len(trials) > 64 {
		return nil, fmt.Errorf("trials 数 %d 超界（1-64）", len(trials))
	}
	n := now()
	tj, _ := jsonMarshal(trials)
	res, err := s.DB.Exec(`INSERT INTO hpo_sweeps (name,project,base_model,dataset,backend,status,trials,template,image,gpus,created_at,updated_at)
		VALUES (?,?,?,?,?,'running',?,?,?,?,?,?)`,
		spec.Name, spec.Project, spec.BaseModel, spec.Dataset, backend, tj, spec.Template, spec.Image, spec.GPUs, n, n)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.Get(id)
}

// TrialJobSpec 子任务提交 spec（调用方转 jobs.Submit；平台管资源排队）。
type TrialJobSpec struct {
	SweepID int64
	Trial   TrialSpec
	JobYAML map[string]any // jobs.Spec 形（Kind=train、Command=渲染后命令、Project=继承）
}

// TrialJobs 为 sweep 生成全部子任务 spec（调用方逐个 Submit；JobID 回填 UpdateTrial）。
// 输出隔离（12-19 sweep-med3 诚实记录的模板缺陷修复）：trial 输出写各自
// /workspace/out-t<index>（容器隔离天然成立），禁止写共享 dataset 目录
// （hostPath 多 trial 互踩 → params.json 被最后一个 trial 覆盖）。
// 命令模板可用 {trial_dir} 占位（渲染为 per-trial 输出相对目录）。
func (sw *Sweep) TrialJobs() []TrialJobSpec {
	out := make([]TrialJobSpec, 0, len(sw.Trials))
	for _, tr := range sw.Trials {
		params := map[string]string{}
		for k, v := range tr.Params {
			params[k] = v
		}
		trialDir := fmt.Sprintf("out-t%d", tr.Index)
		params["trial_dir"] = trialDir
		cmd := RenderCommand(sw.commandTemplate(), params)
		out = append(out, TrialJobSpec{
			SweepID: sw.ID, Trial: tr,
			JobYAML: map[string]any{
				"kind": "train", "project": sw.Project, "name": fmt.Sprintf("%s-t%d", sw.Name, tr.Index),
				"gpus": sw.GPUs, "nodes": 1, "command": cmd,
				"dataset": sw.Dataset, "image": sw.Image,
			},
		})
	}
	return out
}

// commandTemplate 从 sweep 存量恢复命令模板（trials params._command 存第一组渲染后命令；
// 模板本体由调用方在 Create 时另行保存——简化：Template 字段回查）。
func (sw *Sweep) commandTemplate() string {
	if sw.Template != "" {
		if t, err := GetTemplate(sw.Template); err == nil {
			return t.Command
		}
	}
	// 自定义 grid：从第一组 params 恢复占位（_command_template 由 Create 时存入 trial 0）
	if len(sw.Trials) > 0 {
		if tpl, ok := sw.Trials[0].Params["_command_template"]; ok {
			return tpl
		}
	}
	return ""
}

// Get / List / UpdateTrial。
func (s *Store) Get(id int64) (*Sweep, error) {
	sw := &Sweep{}
	var trialsJSON string
	err := s.DB.QueryRow(`SELECT id,name,project,base_model,dataset,backend,status,trials,template,COALESCE(image,''),COALESCE(gpus,1),created_at,updated_at
		FROM hpo_sweeps WHERE id=?`, id).
		Scan(&sw.ID, &sw.Name, &sw.Project, &sw.BaseModel, &sw.Dataset, &sw.Backend, &sw.Status, &trialsJSON, &sw.Template, &sw.Image, &sw.GPUs, &sw.CreatedAt, &sw.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("sweep %d 不存在", id)
	}
	if err != nil {
		return nil, err
	}
	_ = jsonUnmarshal([]byte(trialsJSON), &sw.Trials)
	return sw, nil
}

func (s *Store) List() ([]Sweep, error) {
	rows, err := s.DB.Query(`SELECT id,name,project,base_model,dataset,backend,status,trials,template,COALESCE(image,''),COALESCE(gpus,1),created_at,updated_at
		FROM hpo_sweeps ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sweep
	for rows.Next() {
		var sw Sweep
		var trialsJSON string
		if err := rows.Scan(&sw.ID, &sw.Name, &sw.Project, &sw.BaseModel, &sw.Dataset, &sw.Backend, &sw.Status, &trialsJSON, &sw.Template, &sw.Image, &sw.GPUs, &sw.CreatedAt, &sw.UpdatedAt); err != nil {
			return nil, err
		}
		_ = jsonUnmarshal([]byte(trialsJSON), &sw.Trials)
		out = append(out, sw)
	}
	return out, rows.Err()
}

// UpdateTrial 回填子任务状态（提交后 JobID；完成后 Status/PassRate/Score）。
func (s *Store) UpdateTrial(sweepID int64, index int, patch TrialSpec) error {
	sw, err := s.Get(sweepID)
	if err != nil {
		return err
	}
	if index < 0 || index >= len(sw.Trials) {
		return fmt.Errorf("trial index %d 越界（0-%d）", index, len(sw.Trials)-1)
	}
	t := &sw.Trials[index]
	if patch.JobID != "" {
		t.JobID = patch.JobID
	}
	if patch.Status != "" {
		t.Status = patch.Status
	}
	if patch.PassRate >= 0 {
		t.PassRate = patch.PassRate
	}
	if patch.AvgScore > 0 {
		t.AvgScore = patch.AvgScore
	}
	if patch.ResultJSON != "" {
		t.ResultJSON = patch.ResultJSON
	}
	// 全部终态 → sweep done
	allDone := true
	for _, tr := range sw.Trials {
		if tr.Status != "done" && tr.Status != "failed" {
			allDone = false
			break
		}
	}
	if allDone {
		sw.Status = "done"
	}
	tj, _ := jsonMarshal(sw.Trials)
	_, err = s.DB.Exec(`UPDATE hpo_sweeps SET trials=?, status=?, updated_at=? WHERE id=?`, tj, sw.Status, now(), sweepID)
	return err
}

// Report F-H-02 评测驱动排序报告（pass_rate 降序，failed 沉底）。
type Report struct {
	SweepID int64       `json:"sweep_id"`
	Best    *TrialSpec  `json:"best,omitempty"`
	Ranking []TrialSpec `json:"ranking"`
	Note    string      `json:"note"`
}

// BuildReport 生成排序报告（最优组一键注册的候选）。
func BuildReport(sw *Sweep) *Report {
	r := &Report{SweepID: sw.ID}
	for _, t := range sw.Trials {
		r.Ranking = append(r.Ranking, t)
	}
	sort.SliceStable(r.Ranking, func(i, j int) bool {
		// done 优先，failed 沉底；组内 pass_rate 降序
		if (r.Ranking[i].Status == "done") != (r.Ranking[j].Status == "done") {
			return r.Ranking[i].Status == "done"
		}
		return r.Ranking[i].PassRate > r.Ranking[j].PassRate
	})
	for i := range r.Ranking {
		if r.Ranking[i].Status == "done" && r.Ranking[i].PassRate >= 0 {
			best := r.Ranking[i]
			r.Best = &best
			break
		}
	}
	if r.Best == nil {
		r.Note = "无成功试验（全部 failed 或未评测）"
	} else {
		r.Note = fmt.Sprintf("最优组 #%d（params=%v pass_rate=%.1f%%）——可一键注册 adapter", r.Best.Index, r.Best.Params, r.Best.PassRate)
	}
	return r
}

// ---- JSON helper（避免 import 循环的薄封装）----

func jsonMarshal(v any) ([]byte, error)   { return json.Marshal(v) }
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
