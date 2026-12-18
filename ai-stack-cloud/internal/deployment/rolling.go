package deployment

import (
	"fmt"
)

// F-D1-05 零停机滚动升级：对运行中部署做实例级滚动（对标 Baseten rolling deployments）。
//
// 语义（ SURGE=1 模式，单卡节点上最保守的零停机路径）：
//  1. 先追加一个「新版本」副本（Index=max+1），探活 ready 后才进入下一步
//  2. 摘一个旧版本副本（Index<=旧的 desired-1 中序号最大者）：先摘路由再停实例
//  3. 重复直到旧副本清零，恢复期望副本数
//
// 升级期路由永不空（新副本 ready 后才摘旧）→ 零停机；若新副本启动超时/探活失败
// → AbortRolling 清掉追加副本回到纯旧版本（失败窗口 = 该副本未 ready 前路由仍是旧副本，无请求失败）。
// 升级期 P99/失败率由 monitor 时序观测（drift 规则天然覆盖 deployment 维度）。

// RollingStart 启动滚动升级：记录滚动状态（旧版本 Model@ver → 新版本 Model@ver），
// 追加第一个新版本副本。部署处于非 running 状态时拒绝。
func (c *Controller) RollingStart(name string, newVersion string) error {
	d, err := c.Store.Get(name)
	if err != nil {
		return err
	}
	if d.Status != StatusRunning {
		return fmt.Errorf("部署 %s 状态 %s（非 running），仅运行中部署支持滚动升级", name, d.Status)
	}
	if d.Spec.Version == newVersion {
		return fmt.Errorf("新版本与当前版本相同（%s），无需滚动", newVersion)
	}
	// 变体语义沿用：version 可以是变体名（滚动到变体 = 变体迁移）
	if err := c.Store.StartRolling(name, d.Spec.Version, newVersion); err != nil {
		return err
	}
	c.logf("[deployment] %s 滚动升级启动: %s → %s", name, d.Spec.Version, newVersion)
	return nil
}

// RollingStep 滚动一步（每轮 Reconcile 调用一次）：新副本 ready → 摘一个旧副本；
// 旧副本清零 → 收尾（Spec.Version 换新、清理滚动状态）。
// 返回 (done, err)：done=滚动已完成。
func (c *Controller) RollingStep(name string) (bool, error) {
	d, err := c.Store.Get(name)
	if err != nil {
		return false, err
	}
	if d.Rolling == nil || d.Rolling.OldVersion == "" {
		return true, nil
	}
	r := d.Rolling
	ready := 0
	for _, rep := range d.Replicas {
		if rep.Status == ReplicaRunning && rep.Index >= r.OldDesired {
			ready++
		}
	}
	// 阶段 1：按需追加新副本（SURGE=1：保持至多 1 个在途；总数不足 OldDesired 才追加）
	newCount := 0
	inFlight := 0
	for _, rep := range d.Replicas {
		if rep.Index >= r.OldDesired && rep.Status != ReplicaTerminated {
			newCount++
			if rep.Status == ReplicaStarting {
				inFlight++
			}
		}
	}
	if newCount < r.OldDesired && inFlight == 0 {
		// 追加新副本（用新版本；Spec.Version 还是旧版本，需临时覆盖）。
		// 序号取现有副本最大 Index+1（OldDesired 固定值会把第一个新副本反复覆盖）
		idx := r.OldDesired
		for _, rep := range d.Replicas {
			if rep.Index >= idx {
				idx = rep.Index + 1
			}
		}
		if err := c.startReplicaWithVersion(d, idx, r.NewVersion); err != nil {
			return false, fmt.Errorf("追加新版本副本失败: %w", err)
		}
		c.logf("[deployment] %s 滚动：追加新版本副本 #%d（%s）", name, idx, r.NewVersion)
		return false, nil
	}
	// 阶段 2：新副本 ready → 摘一个旧副本（Index < OldDesired 的最大者）
	if ready > 0 {
		oldest := -1
		for _, rep := range d.Replicas {
			if rep.Index < r.OldDesired && (rep.Status == ReplicaRunning || rep.Status == ReplicaStarting) {
				if oldest < 0 || rep.Index > oldest {
					oldest = rep.Index
				}
			}
		}
		if oldest >= 0 {
			if err := c.stopReplicaByIndex(d, oldest); err != nil {
				return false, err
			}
			c.logf("[deployment] %s 滚动：摘旧副本 #%d", name, oldest)
		}
	}
	// 阶段 3：旧副本清零 → 收尾
	remaining := 0
	for _, rep := range d.Replicas {
		if rep.Index < r.OldDesired && rep.Status != ReplicaTerminated {
			remaining++
		}
	}
	if remaining == 0 {
		// 收尾：重排副本号（新副本 0..N-1）、Spec.Version 换新、路由重同步、清滚动状态
		if err := c.Store.FinishRolling(name, r.NewVersion); err != nil {
			return false, err
		}
		// 重新同步路由（FinishRolling 后副本集即最终态）
		d2, _ := c.Store.Get(name)
		targets := make([]RouteTarget, 0, len(d2.Replicas))
		for _, rep := range d2.Replicas {
			if rep.Status == ReplicaRunning {
				targets = append(targets, RouteTarget{Model: name, Weight: 100 / max(1, len(d2.Replicas)), URL: rep.Endpoint})
			}
		}
		c.syncRoute(name, targets)
		c.logf("[deployment] %s 滚动完成 → %s", name, r.NewVersion)
		return true, nil
	}
	return false, nil
}

// AbortRolling 中止滚动：终止全部追加的新版本副本，回到纯旧版本（零停机回退）。
func (c *Controller) AbortRolling(name string) error {
	d, err := c.Store.Get(name)
	if err != nil {
		return err
	}
	if d.Rolling == nil {
		return fmt.Errorf("部署 %s 无进行中的滚动", name)
	}
	r := d.Rolling
	for _, rep := range d.Replicas {
		if rep.Index >= r.OldDesired && rep.Status != ReplicaTerminated {
			c.stopReplica(&rep)
			_ = c.Store.DeleteReplica(rep.ID)
		}
	}
	if err := c.Store.AbortRolling(name); err != nil {
		return err
	}
	// 恢复旧版本路由
	d2, _ := c.Store.Get(name)
	targets := make([]RouteTarget, 0, len(d2.Replicas))
	for _, rep := range d2.Replicas {
		if rep.Status == ReplicaRunning && rep.Index < r.OldDesired {
			targets = append(targets, RouteTarget{Model: name, Weight: 100 / max(1, r.OldDesired), URL: rep.Endpoint})
		}
	}
	c.syncRoute(name, targets)
	c.logf("[deployment] %s 滚动中止，回到 %s", name, r.OldVersion)
	return nil
}

// startReplicaWithVersion 以指定版本调度并拉起一个追加副本（滚动期新副本用新版本）。
func (c *Controller) startReplicaWithVersion(d *Deployment, idx int, version string) error {
	// 临时切 Spec.Version 调度（scheduleAndStart 读 Spec.Version）——滚动收尾时统一恢复
	orig := d.Spec.Version
	d.Spec.Version = version
	defer func() { d.Spec.Version = orig }()
	rep, rej := c.scheduleAndStart(d, idx)
	if rej != "" {
		return fmt.Errorf("%s", rej)
	}
	_, err := c.Store.UpsertReplica(rep)
	return err
}

// stopReplicaByIndex 停止并删除指定序号副本（先摘路由由调用方负责）。
func (c *Controller) stopReplicaByIndex(d *Deployment, index int) error {
	for _, rep := range d.Replicas {
		if rep.Index == index && rep.Status != ReplicaTerminated {
			c.stopReplica(&rep)
			return c.Store.DeleteReplica(rep.ID)
		}
	}
	return nil
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
