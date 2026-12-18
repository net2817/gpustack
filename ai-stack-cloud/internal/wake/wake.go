// Package wake 实现缩零部署唤醒 API 与权重预取（PRD F-I-08，N5 提前落地代码面）。
//
// 场景：autoscale 缩零（min_replicas=0）后，部署路由被摘（网关 404）。业务侧
// 需要一个显式唤醒入口——POST /api/deployments/<name>/wake：把期望副本恢复到
// 唤醒前水平（或指定值）+ 路由自动重挂（Reconcile 语义）；配合 F-O-08 权重预取
//（模型已 ready 时跳过下载——冷启动可量化对比的机制面）。
//
// 设计：WakeRecord 表记录「唤醒前副本数」（缩零前快照），wake 时恢复+清记录。
// 冷启动时间测量：wake 请求时间戳 vs 部署转 ready 时间戳（deployment_usage
// started_at 即副本启动时刻）——Baseten cached weights/wake 语义的平台化实现。
//
// 验收（PRD）：缩零部署唤醒时间可测；权重预取后冷启动可量化对比。
// 真机测量列 GPU 窗口（80 机单卡：缩零→wake→计时）。
package wake

import (
	"database/sql"
	"fmt"
	"time"
)

// Record 缩零前快照（wake 恢复依据）。
type Record struct {
	Deployment string    `json:"deployment"`
	PrevReplicas int     `json:"prev_replicas"` // 缩 0 前副本数
	ScaledAt   string    `json:"scaled_at"`     // 缩零时刻
	WeightPrefetched bool `json:"weight_prefetched"` // 权重预热标记（池内已 ready = true）
}

// Store wake 记录存储。
type Store struct{ DB *sql.DB }

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS wake_records (
	deployment TEXT PRIMARY KEY,
	prev_replicas INTEGER NOT NULL,
	scaled_at TEXT NOT NULL,
	weight_prefetched INTEGER NOT NULL DEFAULT 0
)`); err != nil {
		return nil, err
	}
	return &Store{DB: db}, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// OnScaleToZero 缩零钩子（autoscale/Scale 调用方在 replicas=0 时记录快照）。
// weightReady：模型在本地池已 ready（权重预取生效——冷启动只含引擎拉起不含下载）。
func (s *Store) OnScaleToZero(deployment string, prevReplicas int, weightReady bool) error {
	if prevReplicas <= 0 {
		return nil // 已是 0，无快照意义
	}
	_, err := s.DB.Exec(`INSERT INTO wake_records (deployment,prev_replicas,scaled_at,weight_prefetched)
		VALUES (?,?,?,?) ON CONFLICT(deployment) DO UPDATE SET
		prev_replicas=excluded.prev_replicas, scaled_at=excluded.scaled_at, weight_prefetched=excluded.weight_prefetched`,
		deployment, prevReplicas, now(), boolInt(weightReady))
	return err
}

// OnScaleUp 非零副本钩子：清 wake 快照（running 状态无需唤醒）。
func (s *Store) OnScaleUp(deployment string) error {
	_, err := s.DB.Exec(`DELETE FROM wake_records WHERE deployment=?`, deployment)
	return err
}

// WakeRequest 唤醒决策：返回应恢复的副本数（0=无快照，调用方按 min_replicas 兜底）
// 与冷启动测量起点。
func (s *Store) WakeRequest(deployment string) (*Record, error) {
	r := &Record{}
	var prefetched int
	err := s.DB.QueryRow(`SELECT deployment, prev_replicas, scaled_at, weight_prefetched
		FROM wake_records WHERE deployment=?`, deployment).
		Scan(&r.Deployment, &r.PrevReplicas, &r.ScaledAt, &prefetched)
	if err == sql.ErrNoRows {
		return nil, nil // 无快照：从未缩零过，调用方用 autoscale min_replicas 语义
	}
	if err != nil {
		return nil, err
	}
	r.WeightPrefetched = prefetched == 1
	return r, nil
}

// WakeResult 唤醒结果（冷启动测量面）。
type WakeResult struct {
	Deployment      string  `json:"deployment"`
	RestoredReplicas int    `json:"restored_replicas"`
	WasPrefetched   bool    `json:"weight_prefetched"`
	ColdStartMs     float64 `json:"cold_start_ms"` // wake 请求 → 副本 ready 的毫秒数（真机测量填充）
}

// CompleteWake 唤醒完成回填（副本 ready 时调用——测量冷启动）。
// 清除快照并返回完整测量（可入 monitor 时序：wake.cold_start_ms/<deployment>）。
func (s *Store) CompleteWake(deployment string, readyAt time.Time) (*WakeResult, error) {
	r, err := s.WakeRequest(deployment)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("部署 %s 无唤醒记录", deployment)
	}
	scaledAt, err := time.Parse(time.RFC3339, r.ScaledAt)
	if err != nil {
		return nil, fmt.Errorf("缩零时刻解析: %w", err)
	}
	res := &WakeResult{
		Deployment: deployment, RestoredReplicas: r.PrevReplicas,
		WasPrefetched: r.WeightPrefetched,
		ColdStartMs:   readyAt.Sub(scaledAt).Seconds() * 1000,
	}
	if err := s.OnScaleUp(deployment); err != nil {
		return nil, err
	}
	return res, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
