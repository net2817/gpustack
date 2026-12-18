// Package node 实现节点与 GPU 管理（PRD F-C01）。
//
// 规则：
//  1. 裸机与 K8s 节点混合纳管（agent 统一上报，mode 字段区分）
//  2. agent 自动探测卡型号/显存/驱动/温度/功耗/利用率/互联拓扑
//  3. 状态刷新延迟 < 30s（agent 默认 15s 心跳）
//  4. 节点打标签，支持按标签调度
//  5. 失联 60s 标记 unavailable；不立即回收其上任务（任务回收由调度器处理）
package node

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// GPU 单卡信息（agent 上报原文）。
type GPU struct {
	Index      int    `json:"index"`
	Model      string `json:"model"`
	VramMB     int64  `json:"vram_mb"`
	UsedMB     int64  `json:"used_mb"`
	Driver     string `json:"driver"`
	TempC      int    `json:"temp_c"`
	PowerW     int    `json:"power_w"`
	UtilPct    int    `json:"util_pct"`
	Topology   string `json:"topology,omitempty"` // NVLink 拓扑摘要
	MigEnabled bool   `json:"mig_enabled,omitempty"`
}

// Node 节点台账。
type Node struct {
	ID           string            `json:"id"`
	Hostname     string            `json:"hostname"`
	Address      string            `json:"address,omitempty"` // agent 上报的本机可达 IP（Deployment 端点/探测用；空=回退 hostname）
	Mode         string            `json:"mode"`              // baremetal / k8s
	Labels       map[string]string `json:"labels"`
	GPUs         []GPU             `json:"gpus"`
	Status       string            `json:"status"` // online / unavailable
	LastSeen     string            `json:"last_seen"`
	AgentVersion string            `json:"agent_version"`
}

// Registry 节点注册表。
type Registry struct {
	DB *sql.DB
	// LostAfter 失联阈值（默认 60s，PRD 规则）
	LostAfter time.Duration
	// NowFn 可注入
	NowFn func() time.Time
}

// New 创建 Registry。
func New(db *sql.DB) *Registry {
	return &Registry{DB: db, LostAfter: 60 * time.Second, NowFn: time.Now}
}

// Heartbeat agent 心跳：上报卡指标，刷新 last_seen，状态恢复 online。
// 新节点自动纳管；标签以 agent 首报为准（后续云端可改，心跳不覆盖 labels）。
func (r *Registry) Heartbeat(n Node) error {
	now := r.NowFn().UTC().Format(time.RFC3339)
	gpus, _ := json.Marshal(n.GPUs)
	var existing string
	err := r.DB.QueryRow(`SELECT labels FROM nodes WHERE id=?`, n.ID).Scan(&existing)
	switch {
	case err == sql.ErrNoRows:
		labels, _ := json.Marshal(n.Labels)
		_, err = r.DB.Exec(`INSERT INTO nodes (id,hostname,address,mode,labels,gpus,status,last_seen,agent_version)
			VALUES (?,?,?,?,?,?,'online',?,?)`, n.ID, n.Hostname, n.Address, n.Mode, string(labels), string(gpus), now, n.AgentVersion)
		if err != nil {
			return fmt.Errorf("纳管新节点 %s: %w", n.ID, err)
		}
		return nil
	case err != nil:
		return err
	}
	// 已存在：不覆盖 labels（云端可运营调整）
	_, err = r.DB.Exec(`UPDATE nodes SET hostname=?, address=?, mode=?, gpus=?, status='online', last_seen=?, agent_version=? WHERE id=?`,
		n.Hostname, n.Address, n.Mode, string(gpus), now, n.AgentVersion, n.ID)
	return err
}

// Sweep 将超时未心跳的节点标记 unavailable（返回被标记的节点 ID）。
// 失联节点不删除台账、不回收任务（PRD：不立即回收）。
func (r *Registry) Sweep() ([]string, error) {
	cutoff := r.NowFn().UTC().Add(-r.LostAfter).Format(time.RFC3339)
	rows, err := r.DB.Query(`SELECT id FROM nodes WHERE status='online' AND last_seen < ?`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := r.DB.Exec(`UPDATE nodes SET status='unavailable' WHERE id=?`, id); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// List 列出节点（可按标签过滤：k=v 全匹配）。
func (r *Registry) List(labels map[string]string) ([]Node, error) {
	rows, err := r.DB.Query(`SELECT id,hostname,address,mode,labels,gpus,status,last_seen,agent_version FROM nodes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		var n Node
		var labelsRaw, gpusRaw string
		if err := rows.Scan(&n.ID, &n.Hostname, &n.Address, &n.Mode, &labelsRaw, &gpusRaw, &n.Status, &n.LastSeen, &n.AgentVersion); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(labelsRaw), &n.Labels)
		_ = json.Unmarshal([]byte(gpusRaw), &n.GPUs)
		if matchLabels(n.Labels, labels) {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// SetLabels 更新节点标签（按标签调度的运营入口）。
func (r *Registry) SetLabels(id string, labels map[string]string) error {
	raw, _ := json.Marshal(labels)
	res, err := r.DB.Exec(`UPDATE nodes SET labels=? WHERE id=?`, string(raw), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("节点 %s 不存在", id)
	}
	return nil
}

// matchLabels 全匹配（节点须含全部指定键值）。
func matchLabels(node, want map[string]string) bool {
	for k, v := range want {
		if node[k] != v {
			return false
		}
	}
	return true
}
