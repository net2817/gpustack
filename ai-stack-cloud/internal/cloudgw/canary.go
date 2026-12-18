package cloudgw

// canary.go：多部署灰度叠加层（C08 发布控制器 → Deployment 路由的接线）。
//
// 背景（路由双机制）：
//   - Deployment 副本集：SetRouteTargets 按「部署名 = 路由名」整体替换该路由的
//     targets（Reconcile 每次 converge 全量重写，副本增减/重启换 endpoint 自动跟随）；
//   - 灰度权重：SetRouteWeights 按 target.Model 匹配改权重——只适用于「同一路由
//     挂多版本 target」的旧形态；新版本是独立 Deployment（部署名即其自身路由名）时，
//     该名字不在基线路由的 targets 里，旧语义直接报「无 model」。
//
// 本文件引入**灰度叠加层（canary overlay）**，与副本集机制解耦：
//   - SetRouteWeights(route, canaryName, w, 100-w)：canaryName 不在基线 targets 中时，
//     登记叠加项 {canaryName: w%}，基线 targets 保持不动 → Deployment.Reconcile
//     的全量替换永远不会抹掉灰度项（父路由 ≠ Deployment 路由，两套机制无交集）；
//   - pickTarget(route)：先按叠加份额抽取（0-100%），抽中灰度份额 → 委托到
//     canaryName 自己的路由（其 running 副本 targets，活的引用，委托深度 1）；
//     无叠加项/抽不中 → 走基线 targets 加权随机（原语义）；
//   - 回落：抽中灰度份额但灰度路由不存在/无可用 target/自引用 → 回落基线，
//     保证服务连续性；灰度无实例期间请求全部落在基线 → 观察窗样本不足，
//     发布门禁（min_samples 按失败）自然兜住闭环，不需要额外告警通路；
//   - 权重 0 / 快照恢复 / 路由删除：清叠加项（幂等回滚 = SetWeights(canary,0,100)）。
//
// 线程安全：canary map 与 cfg.Routes 同持 g.mu（pickTarget 读 / Set* 写同锁）。

// canaryEntry 灰度叠加项。
type canaryEntry struct {
	Weight int // 灰度流量百分比 0-100（其余份额走基线）
}

// setCanary 登记/更新/删除叠加项（w<=0 删除；删空后回收路由键）。持锁调用。
func (g *Gateway) setCanary(route, model string, w int) {
	if g.canary == nil {
		g.canary = map[string]map[string]*canaryEntry{}
	}
	m, ok := g.canary[route]
	if !ok {
		if w <= 0 {
			return
		}
		m = map[string]*canaryEntry{}
		g.canary[route] = m
	}
	if w <= 0 {
		delete(m, model)
		if len(m) == 0 {
			delete(g.canary, route)
		}
		return
	}
	m[model] = &canaryEntry{Weight: w}
}

// clearCanaryRoute 清空某路由的全部叠加项（路由删除时调用）。持锁调用。
func (g *Gateway) clearCanaryRoute(route string) {
	if g.canary != nil {
		delete(g.canary, route)
	}
}

// setCanaryRouteWeights 全量重置某路由的叠加项（快照恢复用：weights 中 w<=0 的忽略）。
// 持锁调用。
func (g *Gateway) setCanaryRouteWeights(route string, weights map[string]int) {
	g.clearCanaryRoute(route)
	for model, w := range weights {
		if w > 0 {
			g.setCanary(route, model, w)
		}
	}
}

// routeCanaries 路由灰度叠加快照（控制台/调试视图）。
func (g *Gateway) routeCanaries(route string) map[string]int {
	out := map[string]int{}
	if g.canary == nil {
		return out
	}
	for model, e := range g.canary[route] {
		out[model] = e.Weight
	}
	return out
}

// pickCanary 加权抽取叠加份额；返回命中 model 或 ""（无叠加/抽中基线份额）。
// 多个叠加项按 model 名排序后按权重区间抽取（确定性顺序；rng 仅在调用方持锁时使用）。
func (g *Gateway) pickCanary(route string) string {
	if len(g.canary) == 0 {
		return ""
	}
	m, ok := g.canary[route]
	if !ok || len(m) == 0 {
		return ""
	}
	models := make([]string, 0, len(m))
	for model, e := range m {
		if e.Weight > 0 {
			models = append(models, model)
		}
	}
	if len(models) == 0 {
		return ""
	}
	// 插入排序（模型数个位数，免 import sort）
	for i := 1; i < len(models); i++ {
		for j := i; j > 0 && models[j] < models[j-1]; j-- {
			models[j], models[j-1] = models[j-1], models[j]
		}
	}
	r := g.rng.Intn(100)
	for _, model := range models {
		r -= m[model].Weight
		if r < 0 {
			return model
		}
	}
	return ""
}
