package cloudgw

// admin.go：路由权重热更（发布控制器 C1 接线）。
//
// SetRouteWeights 语义（对齐 release.Orchestrator.Weights 契约）分两种形态：
//
//  1. newModel 在路由 targets 中（同路由多版本，旧形态）：
//     - 按 target.Model 精确匹配
//     - newModel 的权重设为 newWeight；其余**有权重**的 target 按原比例分摊 oldWeight
//     （两 target 场景即 old=100-new；多 target 灰度同样成立）
//     - newWeight=100 → new 独占，其余归 0（保留条目以便回滚）
//     - 回滚 = 再次调用（new/old 对调）或 ResetRoute 恢复快照
//
//  2. newModel 不在路由 targets 中（多部署灰度，新形态 → canary.go 叠加层）：
//     - newModel 视为独立 Deployment（部署名即其自身路由名），登记叠加项
//     {newModel: newWeight%}，基线 targets 不动；pickTarget 抽中份额时委托到
//     newModel 自己的路由（活的副本集，回落基线见 canary.go）
//     - 幂等：同权重重复设置直接成功；w=0 删除叠加项（回滚）
//     - 校验：路由必须存在、基线必须有可用份额（调用前 total>0）、权重 0-100
//
// 线程安全：cfg.Routes 与 canary 在 pickTarget 中同锁读——热更用 mu 保护写，
// pickTarget 处补同一把锁（Go map 并发读写会 panic，必须同锁）。

import (
	"fmt"
)

// SetRouteWeights 热更某路由的 target 权重（灰度推进）。
// 校验：路由存在、newModel 在该路由 targets 中、权重合法（0-100 且总量 >0）。
func (g *Gateway) SetRouteWeights(route, newModel string, newWeight, oldWeight int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	targets, ok := g.cfg.Routes[route]
	if !ok {
		return fmt.Errorf("路由 %q 不存在", route)
	}
	if newWeight < 0 || newWeight > 100 {
		return fmt.Errorf("newWeight 必须在 0-100，得到 %d", newWeight)
	}
	// 形态判定：newModel 是否在基线 targets 中。
	idx := -1
	for i := range targets {
		if targets[i].Model == newModel {
			idx = i
			break
		}
	}
	if idx < 0 {
		// 多部署灰度（叠加层）：newModel = 独立 Deployment（部署名即自身路由名）。
		if newModel == route {
			return fmt.Errorf("灰度 model 与路由 %q 同名（自引用，拒绝）", route)
		}
		// 基线必须有可用份额（当前 targets 总权重 >0；New/Reconcile 已保证，防御性再查）
		total := 0
		for i := range targets {
			if targets[i].Weight > 0 {
				total += targets[i].Weight
			}
		}
		if total <= 0 {
			return fmt.Errorf("路由 %q 基线无可用份额（全 0 权重），拒绝灰度叠加", route)
		}
		g.setCanary(route, newModel, newWeight)
		return nil
	}
	prevAll := make([]int, len(targets))
	for i := range targets {
		prevAll[i] = targets[i].Weight
	}
	prevNew := prevAll[idx]
	if newWeight == prevNew {
		return nil // new 权重未变化（幂等调用）——不改其它 target，直接成功
	}
	// 其余有权重 target 分摊 oldWeight（按原权重比例）
	othersWeight := 0
	for i := range targets {
		if i != idx && targets[i].Weight > 0 {
			othersWeight += targets[i].Weight
		}
	}
	if othersWeight == 0 {
		// 只有 new 有权重：oldWeight 交给非 new 的第一个 target
		// （回滚语义：new 退出 → 基线接管全部；多 target 全 0 场景 oldWeight>0 同样适用）
		targets[idx].Weight = newWeight
		if oldWeight > 0 {
			for i := range targets {
				if i != idx {
					targets[i].Weight = oldWeight
					break
				}
			}
		}
	} else {
		targets[idx].Weight = newWeight
		remain := oldWeight
		for i := range targets {
			if i == idx || targets[i].Weight <= 0 {
				continue
			}
			share := oldWeight * targets[i].Weight / othersWeight
			targets[i].Weight = share
			remain -= share
		}
		// 余数给第一个有权的（保证 oldWeight 严格分完）
		for i := range targets {
			if i != idx && targets[i].Weight > 0 {
				targets[i].Weight += remain
				break
			}
		}
	}
	// 总量校验（防构造出全 0 路由）
	total := 0
	for i := range targets {
		total += targets[i].Weight
	}
	if total <= 0 {
		// new=0 且其余全 0：调用前路由有服务能力（totalBefore>0）即合法的「全量回滚终态」——允许
		// 真正要拒绝的是「调用前后都全 0」的无效构造（New 已保证初始非全 0，此处 prevAll 全 0 才可能）
		totalBefore := 0
		for i := range prevAll {
			totalBefore += prevAll[i]
		}
		if newWeight == 0 && totalBefore > 0 {
			return nil
		}
		for i := range targets {
			targets[i].Weight = prevAll[i]
		}
		return fmt.Errorf("调整后路由总权重为 0，已回滚（newWeight=%d）", newWeight)
	}
	return nil
}

// RouteWeightsSnapshot 路由当前权重（快照，供回滚与查看）。
// 含灰度叠加项（在基线 targets 中不存在的 model = 叠加灰度，权重即其份额）。
func (g *Gateway) RouteWeightsSnapshot(route string) (map[string]int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	targets, ok := g.cfg.Routes[route]
	if !ok {
		return nil, fmt.Errorf("路由 %q 不存在", route)
	}
	out := make(map[string]int, len(targets))
	for i := range targets {
		out[targets[i].Model] = targets[i].Weight
	}
	for model, w := range g.routeCanaries(route) {
		out[model] = w
	}
	return out, nil
}

// ResetRoute 用快照整体恢复（回滚场景）。
// 叠加项以快照为准全量重置：快照中没有的叠加项一律清掉（与旧字段「只改快照
// 中存在的 model」互补；灰度 model 不在 targets 里，只能靠快照 map 表达）。
func (g *Gateway) ResetRoute(route string, snapshot map[string]int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	targets, ok := g.cfg.Routes[route]
	if !ok {
		return fmt.Errorf("路由 %q 不存在", route)
	}
	total := 0
	for i := range targets {
		if w, ok := snapshot[targets[i].Model]; ok {
			targets[i].Weight = w
		}
		total += targets[i].Weight
	}
	// 叠加项：快照中不在基线 targets 里的 model 即灰度叠加（w<=0 视为无）
	baseModels := map[string]bool{}
	for i := range targets {
		baseModels[targets[i].Model] = true
	}
	canaryW := map[string]int{}
	for model, w := range snapshot {
		if !baseModels[model] && w > 0 {
			canaryW[model] = w
		}
	}
	g.setCanaryRouteWeights(route, canaryW)
	if total <= 0 {
		return fmt.Errorf("快照总权重为 0，拒绝恢复")
	}
	return nil
}
