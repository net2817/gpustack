package cloudgw

// deploy_routes.go：Deployment 控制器用的动态路由同步（副本集合级）。
//
// 与 SetRouteWeights（灰度权重，按 target.Model 匹配）不同：
// 这里按「部署名 = 路由名」整体替换该路由的 targets（Deployment 的 running 副本 endpoint）。
// targets 为空 → 删除路由（缩到 0 不接流量；pickTarget 对未知路由返回 404）。

import (
	"fmt"
	"net/url"
)

// SetRouteTargets 设置/替换路由 targets（route 不存在则创建；空 targets 等价删除路由）。
// 全部持 g.mu（pickTarget 同锁读，热更安全）。
func (g *Gateway) SetRouteTargets(route string, targets []Target) error {
	if route == "" {
		return fmt.Errorf("路由名为空")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(targets) == 0 {
		delete(g.cfg.Routes, route)
		return nil
	}
	total := 0
	for _, t := range targets {
		if t.Model == "" {
			return fmt.Errorf("路由 %s 存在空 model 的 target", route)
		}
		if t.Weight < 0 {
			return fmt.Errorf("路由 %s 存在负权重", route)
		}
		if _, err := url.Parse(t.URL); err != nil {
			return fmt.Errorf("路由 %s 的 target URL 无效: %w", route, err)
		}
		total += t.Weight
	}
	if total == 0 {
		return fmt.Errorf("路由 %s 的 targets 全 0 权重（不可用）", route)
	}
	cp := make([]Target, len(targets))
	copy(cp, targets)
	g.cfg.Routes[route] = cp
	return nil
}

// RouteTargets 路由当前 targets 快照。
func (g *Gateway) RouteTargets(route string) ([]Target, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	targets, ok := g.cfg.Routes[route]
	if !ok {
		return nil, fmt.Errorf("路由 %q 不存在", route)
	}
	out := make([]Target, len(targets))
	copy(out, targets)
	return out, nil
}

// DeleteRoute 删除路由（幂等）；叠加在本路由上的灰度项一并清理。
func (g *Gateway) DeleteRoute(route string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.cfg.Routes, route)
	g.clearCanaryRoute(route)
	return nil
}
