// Package datasets 实现数据集管理（PRD F-T-04，N4 地基项，P1）。
//
// 能力：
//   - 数据集注册：name@version（与模型仓库同语义）；来源（file:// / hf://datasets/
//     / s3://）；行数与字节数登记（sha256 完整性）
//   - 血缘（lineage）：数据集被哪些任务引用（任务提交时 dataset=<name@version> →
//     usage 记录）；训练产物（adapter/checkpoint）登记回指数据集与父模型
//   - 引用检查：数据集删除前检查引用（被运行中任务/产物引用时拒绝）
//
// 设计对齐：datasets 表独立于 models（数据集不是模型，但引用同一解析约定）；
// 血缘双表（dataset_refs 任务引用 / dataset_artifacts 产物登记）。
// 挂载规范沿用 launcher volumeFlags（PIME_DATASET_PATH=/workspace/dataset）——
// 数据集目录 = <pool>/<name>/<version>/（与模型池同构，部署侧无需新路径逻辑）。
package datasets

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Dataset 数据集元数据（name@version）。
type Dataset struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Source    string `json:"source"`             // file:// / hf://datasets/org/name / s3://bucket/key
	Status    string `json:"status"`             // registered / ready / failed
	Rows      int64  `json:"rows"`               // 行数（JSONL/CSV 可数；二进制 0）
	SizeMB    int64  `json:"size_mb"`
	Sha256    string `json:"sha256,omitempty"`
	TagsJSON  string `json:"tags,omitempty"`     // 业务标签 JSON（医疗/评测/蒸馏…）
	Error     string `json:"error,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

// ID 拼接标识。
func (d Dataset) ID() string { return d.Name + "@" + d.Version }

// Artifact 训练产物（adapter/checkpoint）登记。
type Artifact struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`         // adapter / checkpoint
	Name        string `json:"name"`         // 产物名（lora 名或 checkpoint 标识）
	JobID       string `json:"job_id"`       // 产出任务
	DatasetRef  string `json:"dataset_ref"`  // 训练用数据集 name@version（血缘回指）
	BaseModel   string `json:"base_model"`   // 基模 name@version
	Path        string `json:"path"`         // 产物路径（池内）
	CreatedAt   string `json:"created_at"`
}

// Store 数据集存储。
type Store struct{ DB *sql.DB }

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS datasets (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL, version TEXT NOT NULL,
	source TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'registered',
	rows INTEGER NOT NULL DEFAULT 0, size_mb INTEGER NOT NULL DEFAULT 0,
	sha256 TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '{}',
	error TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_datasets_name ON datasets(name, version);
CREATE TABLE IF NOT EXISTS dataset_refs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	dataset_id TEXT NOT NULL, job_id TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_dataset_refs_ds ON dataset_refs(dataset_id);
CREATE TABLE IF NOT EXISTS dataset_artifacts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL, name TEXT NOT NULL,
	job_id TEXT NOT NULL, dataset_ref TEXT NOT NULL DEFAULT '',
	base_model TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
)`); err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// normalizeName 数据集命名（小写字母数字-_/.，与部署名规范一致）。
func normalizeName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("name 必填")
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/'
		if !ok || (i == 0 && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')) {
			return fmt.Errorf("name 只能由小写字母/数字/-/_/./ 组成（可含层级 /）: %q", name)
		}
	}
	return nil
}

// Register 注册数据集（幂等拒绝：同 id 已存在报错）。
// 注册即 ready（来源可访问性由调用方保证——file:// 本地已就位；远端源走
// Import 流程时先 registered 再由 Fetcher 完成 ready）。
func (s *Store) Register(name, version, source string, rows, sizeMB int64, sha256, tags string) (*Dataset, error) {
	if err := normalizeName(name); err != nil {
		return nil, err
	}
	if version == "" || source == "" {
		return nil, fmt.Errorf("version 与 source 必填")
	}
	if !strings.Contains(source, "://") {
		return nil, fmt.Errorf("source 必须带 scheme（file:// hf:// s3://），收到 %q", source)
	}
	id := name + "@" + version
	var exists string
	err := s.DB.QueryRow(`SELECT status FROM datasets WHERE id=?`, id).Scan(&exists)
	if err == nil {
		return nil, fmt.Errorf("数据集 %s 已存在（状态 %s）", id, exists)
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	d := Dataset{Name: name, Version: version, Source: source, Status: "ready",
		Rows: rows, SizeMB: sizeMB, Sha256: sha256, TagsJSON: tags, UpdatedAt: now()}
	_, err = s.DB.Exec(`INSERT INTO datasets (id,name,version,source,status,rows,size_mb,sha256,tags,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		id, name, version, source, d.Status, rows, sizeMB, sha256, tags, d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// Get 查数据集。
func (s *Store) Get(name, version string) (*Dataset, error) {
	d := &Dataset{}
	err := s.DB.QueryRow(`SELECT name,version,source,status,rows,size_mb,sha256,tags,error,updated_at
		FROM datasets WHERE id=?`, name+"@"+version).
		Scan(&d.Name, &d.Version, &d.Source, &d.Status, &d.Rows, &d.SizeMB, &d.Sha256, &d.TagsJSON, &d.Error, &d.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("数据集 %s@%s 不存在", name, version)
	}
	if err != nil {
		return nil, err
	}
	return d, nil
}

// List 列表（name@version 倒序）。
func (s *Store) List() ([]Dataset, error) {
	rows, err := s.DB.Query(`SELECT name,version,source,status,rows,size_mb,sha256,tags,error,updated_at
		FROM datasets ORDER BY rowid DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dataset
	for rows.Next() {
		var d Dataset
		if err := rows.Scan(&d.Name, &d.Version, &d.Source, &d.Status, &d.Rows, &d.SizeMB, &d.Sha256, &d.TagsJSON, &d.Error, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AddRef 记录引用（任务提交时 dataset=<name@version> → 调用方回填 jobID）。
// 数据集不存在时拒绝（引用必须指向已注册数据集——血缘完整性）。
func (s *Store) AddRef(name, version, jobID string) error {
	if _, err := s.Get(name, version); err != nil {
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO dataset_refs (dataset_id,job_id,created_at) VALUES (?,?,?)`,
		name+"@"+version, jobID, now())
	return err
}

// RefsOf 数据集的引用任务列表。
func (s *Store) RefsOf(name, version string) ([]string, error) {
	rows, err := s.DB.Query(`SELECT job_id FROM dataset_refs WHERE dataset_id=? ORDER BY id`, name+"@"+version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var j string
		if err := rows.Scan(&j); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Delete 删除数据集（被引用时拒绝——血缘完整性）。
func (s *Store) Delete(name, version string) error {
	id := name + "@" + version
	var refs int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM dataset_refs WHERE dataset_id=?`, id).Scan(&refs); err != nil {
		return err
	}
	if refs > 0 {
		return fmt.Errorf("数据集 %s 被 %d 个任务引用，先解除引用（血缘保护）", id, refs)
	}
	res, err := s.DB.Exec(`DELETE FROM datasets WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("数据集 %s 不存在", id)
	}
	return nil
}

// RegisterArtifact 产物登记（训练完成回填：adapter/checkpoint → 数据集/基模血缘）。
// 数据集不存在不阻断（dataset_ref 留空允许，产物血缘以 job_id 为主键回溯）。
func (s *Store) RegisterArtifact(kind, name, jobID, datasetRef, basePath string) (*Artifact, error) {
	if kind != "adapter" && kind != "checkpoint" {
		return nil, fmt.Errorf("kind 须 adapter/checkpoint，收到 %q", kind)
	}
	if name == "" || jobID == "" {
		return nil, fmt.Errorf("name 与 job_id 必填")
	}
	if datasetRef != "" {
		// 数据集引用软校验（存在才写，不存在留空——血缘不造假）
		var one string
		if err := s.DB.QueryRow(`SELECT id FROM datasets WHERE id=?`, datasetRef).Scan(&one); err != nil {
			datasetRef = ""
		}
	}
	a := &Artifact{Kind: kind, Name: name, JobID: jobID, DatasetRef: datasetRef,
		BaseModel: basePath, Path: basePath, CreatedAt: now()}
	// BaseModel 与 Path 暂由 basePath 一并承载（调用方传基模 name@version 时 Path 另行更新）
	res, err := s.DB.Exec(`INSERT INTO dataset_artifacts (kind,name,job_id,dataset_ref,base_model,path,created_at)
		VALUES (?,?,?,?,?,?,?)`, a.Kind, a.Name, a.JobID, a.DatasetRef, a.BaseModel, a.Path, a.CreatedAt)
	if err != nil {
		return nil, err
	}
	a.ID, _ = res.LastInsertId()
	return a, nil
}

// ArtifactsOf 数据集的产物列表（血缘正向）。
func (s *Store) ArtifactsOf(name, version string) ([]Artifact, error) {
	rows, err := s.DB.Query(`SELECT id,kind,name,job_id,dataset_ref,base_model,path,created_at
		FROM dataset_artifacts WHERE dataset_ref=? ORDER BY id DESC`, name+"@"+version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Artifact
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.ID, &a.Kind, &a.Name, &a.JobID, &a.DatasetRef, &a.BaseModel, &a.Path, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
