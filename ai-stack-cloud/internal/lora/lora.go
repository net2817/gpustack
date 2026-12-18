// Package lora 实现 LoRA adapter 最小闭环（PRD v2.0 N-6，对标补齐第二批）。
//
// 闭环三步（对标缺口「LoRA 回注推理路由」）：
//
//  1. 注册：adapter 元数据落库（name@version 唯一、绑定基模型、rank、目标模块），
//     权重经 Fetcher（复用 internal/sources，hf://ms://s3://file:// 全协议）预下载到池
//  2. 挂载：VLLMArgs 生成 vLLM 启动参数片段
//     --enable-lora --lora-modules name=path --max-lora-rank N
//  3. 回注：网关（cloudgw）把请求 model=adapter 名路由到挂载该 adapter 的
//     基模型路由，上游 model 字段保持 adapter 名（vLLM 原生语义），
//     计量与 trace 的 route 记 adapter 名（业务视角）
//
// 训练侧配套（对标缺口「dataset 挂载规范」）：jobs.Spec.Dataset 字段 +
// PIME_DATASET_PATH 环境变量（jobs 包），本包只负责推理侧。
package lora

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Status adapter 状态：importing（权重拉取中）→ ready（可挂载）→ failed。
const (
	StatusImporting = "importing"
	StatusReady     = "ready"
	StatusFailed    = "failed"
)

// Adapter 一个 LoRA 适配器版本。
type Adapter struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	BaseModel     string `json:"base_model"`     // 绑定的基模型名（name@version 或路由名）
	Source        string `json:"source"`         // hf://org/repo[@rev][/path] 等（复用 sources 全协议）
	Rank          int    `json:"rank"`           // LoRA rank（1-512）
	TargetModules string `json:"target_modules"` // 逗号分隔，如 q_proj,k_proj,v_proj（仅登记，供启动核对）
	Status        string `json:"status"`
	Path          string `json:"path,omitempty"` // 预下载池内路径（ready 后）
	SizeMB        int64  `json:"size_mb,omitempty"`
	Sha256        string `json:"sha256,omitempty"`
	Error         string `json:"error,omitempty"`
	UpdatedAt     string `json:"updated_at"`
}

func (a *Adapter) id() string { return a.Name + "@" + a.Version }

// Registry adapter 注册表。
type Registry struct {
	DB      *sql.DB
	PoolDir string // 权重池（每个 name@version 一个子目录）
	// Fetcher 与 modelctl.Repo 同签名（SourcesFetcher 可直接复用）
	Fetcher func(source, destDir string) (int64, string, error)
	NowFn   func() time.Time
}

// NewRegistry 打开注册表并建表（幂等）。
func NewRegistry(db *sql.DB, poolDir string) (*Registry, error) {
	r := &Registry{DB: db, PoolDir: poolDir, NowFn: time.Now}
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS lora_adapters (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL, version TEXT NOT NULL,
	base_model TEXT NOT NULL, source TEXT NOT NULL,
	rank INTEGER NOT NULL, target_modules TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL, path TEXT NOT NULL DEFAULT '',
	size_mb INTEGER NOT NULL DEFAULT 0, sha256 TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_lora_base ON lora_adapters(base_model);`)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Register 注册并异步预下载。校验：rank 1-512、source 必填、同名同版本拒绝（重导先删）。
func (r *Registry) Register(a Adapter) (*Adapter, error) {
	if a.Name == "" || a.Version == "" {
		return nil, fmt.Errorf("name 与 version 必填")
	}
	if a.BaseModel == "" {
		return nil, fmt.Errorf("base_model 必填（adapter 必须绑定基模型，路由回注按它选 target）")
	}
	if a.Source == "" {
		return nil, fmt.Errorf("source 必填（hf:// ms:// s3:// file://）")
	}
	if a.Rank < 1 || a.Rank > 512 {
		return nil, fmt.Errorf("rank 必须在 1-512（vLLM max_lora_rank 上限），得到 %d", a.Rank)
	}
	a.Status = StatusImporting
	a.UpdatedAt = r.NowFn().UTC().Format(time.RFC3339)
	var exists string
	err := r.DB.QueryRow(`SELECT status FROM lora_adapters WHERE id=?`, a.id()).Scan(&exists)
	if err == nil {
		return nil, fmt.Errorf("adapter %s 已存在（状态 %s）；换 version 或先删除", a.id(), exists)
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	if _, err := r.DB.Exec(`INSERT INTO lora_adapters
		(id,name,version,base_model,source,rank,target_modules,status,path,size_mb,sha256,error,updated_at)
		VALUES (?,?,?,?,?,?,?,?,'',0,'',?,?)`,
		a.id(), a.Name, a.Version, a.BaseModel, a.Source, a.Rank, a.TargetModules, a.Status, "", a.UpdatedAt); err != nil {
		return nil, err
	}
	go r.prefetch(a)
	return &a, nil
}

// prefetch 权重拉取（异步；失败落 failed+error）。
func (r *Registry) prefetch(a Adapter) {
	dest := filepath.Join(r.PoolDir, a.Name, a.Version)
	size, sha, err := func() (int64, string, string) {
		if r.Fetcher == nil {
			return 0, "", "Fetcher 未配置"
		}
		size, sha, err := r.Fetcher(a.Source, dest)
		if err != nil {
			return 0, "", err.Error()
		}
		return size, sha, ""
	}()
	now := r.NowFn().UTC().Format(time.RFC3339)
	if err != "" {
		_, _ = r.DB.Exec(`UPDATE lora_adapters SET status='failed', error=?, updated_at=? WHERE id=?`, err, now, a.id())
		return
	}
	_, _ = r.DB.Exec(`UPDATE lora_adapters SET status='ready', path=?, size_mb=?, sha256=?, updated_at=? WHERE id=?`,
		dest, size, sha, now, a.id())
}

// Get 查单个（waitReady=false 不阻塞）。
func (r *Registry) Get(name, version string) (*Adapter, error) {
	row := r.DB.QueryRow(`SELECT name,version,base_model,source,rank,target_modules,status,path,size_mb,sha256,error,updated_at
		FROM lora_adapters WHERE id=?`, name+"@"+version)
	return scanAdapter(row)
}

// WaitReady 等待预下载完成（超时报错）。
func (r *Registry) WaitReady(name, version string, timeout time.Duration) (*Adapter, error) {
	deadline := time.Now().Add(timeout)
	for {
		a, err := r.Get(name, version)
		if err != nil {
			return nil, err
		}
		switch a.Status {
		case StatusReady:
			return a, nil
		case StatusFailed:
			return nil, fmt.Errorf("adapter %s@%s 拉取失败: %s", name, version, a.Error)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("等待超时（%s），adapter %s@%s 仍在 %s", timeout, name, version, a.Status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// List 全量列表（可按基模型过滤）。
func (r *Registry) List(baseModel string) ([]*Adapter, error) {
	q := `SELECT name,version,base_model,source,rank,target_modules,status,path,size_mb,sha256,error,updated_at
		FROM lora_adapters`
	var args []any
	if baseModel != "" {
		q += ` WHERE base_model=?`
		args = append(args, baseModel)
	}
	q += ` ORDER BY name, version`
	rows, err := r.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Adapter
	for rows.Next() {
		a, err := scanAdapter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ReadyFor 一个基模型下的全部 ready adapter（挂载用）。
func (r *Registry) ReadyFor(baseModel string) ([]*Adapter, error) {
	all, err := r.List(baseModel)
	if err != nil {
		return nil, err
	}
	var out []*Adapter
	for _, a := range all {
		if a.Status == StatusReady {
			out = append(out, a)
		}
	}
	return out, nil
}

// Delete 删除（连权重池目录）。
func (r *Registry) Delete(name, version string) error {
	a, err := r.Get(name, version)
	if err != nil {
		return err
	}
	res, err := r.DB.Exec(`DELETE FROM lora_adapters WHERE id=?`, a.id())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("adapter %s 不存在", a.id())
	}
	if a.Path != "" {
		_ = os.RemoveAll(a.Path)
	}
	return nil
}

func scanAdapter(row interface{ Scan(...any) error }) (*Adapter, error) {
	a := &Adapter{}
	if err := row.Scan(&a.Name, &a.Version, &a.BaseModel, &a.Source, &a.Rank, &a.TargetModules,
		&a.Status, &a.Path, &a.SizeMB, &a.Sha256, &a.Error, &a.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("adapter 不存在")
		}
		return nil, err
	}
	return a, nil
}

// ---------- 引擎挂载参数 ----------

// VLLMArgs 生成 vLLM 启动参数片段（全部 ready 的 adapter 挂到一个实例）。
// 返回nil=无 adapter（不加 --enable-lora）；maxRank 自动取最大 rank。
// 校验：adapter 路径必须存在（ready 拉取后落盘的），否则报错不静默跳过。
func VLLMArgs(adapters []*Adapter) ([]string, error) {
	var out []string
	var ready []*Adapter
	for _, a := range adapters {
		if a.Status != StatusReady {
			return nil, fmt.Errorf("adapter %s 状态 %s 非 ready，不能挂载", a.id(), a.Status)
		}
		if a.Path == "" {
			return nil, fmt.Errorf("adapter %s 缺权重路径", a.id())
		}
		if st, err := os.Stat(a.Path); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("adapter %s 权重目录不可用: %s", a.id(), a.Path)
		}
		ready = append(ready, a)
	}
	if len(ready) == 0 {
		return nil, nil
	}
	out = append(out, "--enable-lora")
	for _, a := range ready {
		out = append(out, "--lora-modules", fmt.Sprintf("%s=%s", a.Name, a.Path))
	}
	maxRank := 0
	for _, a := range ready {
		if a.Rank > maxRank {
			maxRank = a.Rank
		}
	}
	out = append(out, "--max-lora-rank", fmt.Sprint(maxRank))
	return out, nil
}

// ExtraVRAMMB adapter 显存增量估算（保守上界，MB）。
// LoRA 参数量 ≈ 2 × rank × Σ(in+out)；未登记目标模块维度，按 rank 线性保守估算：
// rank 8 ≈ 64MB，rank 64 ≈ 512MB（每 rank 8MB，覆盖 7B 级 hidden 3584 双投影 ×2 bytes 的上界）。
func ExtraVRAMMB(rank int) int64 {
	if rank < 1 {
		rank = 1
	}
	return int64(rank) * 8
}
