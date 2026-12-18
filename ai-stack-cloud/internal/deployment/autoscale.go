package deployment

// autoscale.go：Deployment 自动扩缩策略存储（C06 autoscaler 的策略面）。
//
// 决策引擎在 internal/autoscaler（Evaluate/Tick 纯决策）；本文件负责策略持久化：
//   - 每部署一条策略（deployment 主键）：min/max 副本、P99 阈值（ms）、缩容等待、冷却
//   - 缩容冷却硬性 ≥10min（PRD，normalizeAutoscale 强制）
//   - 实际评估循环在 server（cmd/server/autoscale.go）：每 10s 取信号 → autoscaler.Tick → Controller.Scale

import (
	"database/sql"
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// AutoscalePolicy 单部署自动扩缩策略。
type AutoscalePolicy struct {
	Deployment      string  `json:"deployment"`
	Enabled         bool    `json:"enabled"`
	MinReplicas     int     `json:"min_replicas"`
	MaxReplicas     int     `json:"max_replicas"`
	QueueDepthHigh  int64   `json:"queue_depth_high"` // 0 = 不判
	KVHigh          float64 `json:"kv_high"`          // 0 = 不判
	P99Ms           float64 `json:"p99_ms"`           // P99 阈值（ms；网关 trace 的 TTFT P99）；0 = 不判
	QueueLow        int64   `json:"queue_low"`
	KVLow           float64 `json:"kv_low"`
	ScaleDownAfterS int     `json:"scale_down_after_s"` // 持续低负载多久才缩容（默认 600s）
	CooldownS       int     `json:"cooldown_s"`         // 缩容冷却（强制 ≥600s）
}

// normalizeAutoscale 校验并补默认值。
func normalizeAutoscale(p *AutoscalePolicy) error {
	if p.Deployment == "" {
		return fmt.Errorf("deployment 必填")
	}
	if p.MinReplicas < 0 {
		p.MinReplicas = 0
	}
	if p.MaxReplicas == 0 {
		p.MaxReplicas = p.MinReplicas + 2
	}
	if p.MaxReplicas < p.MinReplicas {
		p.MaxReplicas = p.MinReplicas
	}
	if p.MaxReplicas > 64 {
		return fmt.Errorf("max_replicas 过大（>64）")
	}
	if p.P99Ms < 0 {
		p.P99Ms = 0
	}
	if p.ScaleDownAfterS <= 0 {
		p.ScaleDownAfterS = 600
	}
	if p.CooldownS < 600 {
		p.CooldownS = 600 // PRD：缩容冷却 ≥10min（硬性）
	}
	return nil
}

// ParseAutoscalePolicy YAML → AutoscalePolicy（F-D1-02 清单内联 autoscale 段）。
// 未知字段忽略；经 normalizeAutoscale 校验（cooldown 硬性 ≥600s 等语义一致）。
func ParseAutoscalePolicy(raw []byte) (AutoscalePolicy, error) {
	var p AutoscalePolicy
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("autoscale 段解析失败: %w", err)
	}
	if err := normalizeAutoscale(&p); err != nil {
		return p, err
	}
	return p, nil
}

// SetAutoscale 写入/更新策略（enabled=false 也可存，方便下次启用）。
func (s *Store) SetAutoscale(p AutoscalePolicy) error {
	if err := normalizeAutoscale(&p); err != nil {
		return err
	}
	en := 0
	if p.Enabled {
		en = 1
	}
	_, err := s.DB.Exec(`INSERT INTO deployment_autoscale
		(deployment, enabled, min_replicas, max_replicas, queue_depth_high, kv_high, p99_ms, queue_low, kv_low, scale_down_after_s, cooldown_s, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(deployment) DO UPDATE SET
			enabled=excluded.enabled, min_replicas=excluded.min_replicas, max_replicas=excluded.max_replicas,
			queue_depth_high=excluded.queue_depth_high, kv_high=excluded.kv_high, p99_ms=excluded.p99_ms,
			queue_low=excluded.queue_low, kv_low=excluded.kv_low, scale_down_after_s=excluded.scale_down_after_s,
			cooldown_s=excluded.cooldown_s, updated_at=excluded.updated_at`,
		p.Deployment, en, p.MinReplicas, p.MaxReplicas, p.QueueDepthHigh, p.KVHigh, p.P99Ms, p.QueueLow, p.KVLow, p.ScaleDownAfterS, p.CooldownS, s.now())
	return err
}

func scanAutoscale(row interface{ Scan(...any) error }) (*AutoscalePolicy, error) {
	var p AutoscalePolicy
	var en int
	if err := row.Scan(&p.Deployment, &en, &p.MinReplicas, &p.MaxReplicas, &p.QueueDepthHigh, &p.KVHigh, &p.P99Ms, &p.QueueLow, &p.KVLow, &p.ScaleDownAfterS, &p.CooldownS); err != nil {
		return nil, err
	}
	p.Enabled = en == 1
	return &p, nil
}

// GetAutoscale 查询策略；不存在返回 (nil, nil)。
func (s *Store) GetAutoscale(name string) (*AutoscalePolicy, error) {
	row := s.DB.QueryRow(`SELECT deployment, enabled, min_replicas, max_replicas, queue_depth_high, kv_high, p99_ms, queue_low, kv_low, scale_down_after_s, cooldown_s
		FROM deployment_autoscale WHERE deployment=?`, name)
	p, err := scanAutoscale(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return p, nil
}

// ListAutoscale 全部策略（评估循环用；按部署名排序）。
func (s *Store) ListAutoscale() ([]AutoscalePolicy, error) {
	rows, err := s.DB.Query(`SELECT deployment, enabled, min_replicas, max_replicas, queue_depth_high, kv_high, p99_ms, queue_low, kv_low, scale_down_after_s, cooldown_s
		FROM deployment_autoscale ORDER BY deployment`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AutoscalePolicy{}
	for rows.Next() {
		p, err := scanAutoscale(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// DeleteAutoscale 删除策略（幂等）。
func (s *Store) DeleteAutoscale(name string) error {
	_, err := s.DB.Exec(`DELETE FROM deployment_autoscale WHERE deployment=?`, name)
	return err
}
