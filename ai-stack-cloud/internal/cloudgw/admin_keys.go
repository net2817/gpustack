package cloudgw

// admin_keys.go：网关 API Key 与 LoRA 回注适配器的运行期管理（控制台界面接入）。
//
// 启动时 -gw-keys / -gw-adapters 的配置仍生效；运行期可经控制台增删改
// （server 侧持久化到 SQLite gateway_keys / gateway_adapters，重启后保留）。
// 全部持 g.mu（authKey / pickTarget / ServeHTTP 同锁读，-race 安全）。

import (
	"fmt"
	"sort"
)

// UpsertKey 新增/更新 API Key（Key 必填；同 Key 覆盖）。
func (g *Gateway) UpsertKey(k KeyConfig) error {
	if k.Key == "" {
		return fmt.Errorf("key 不能为空")
	}
	if k.Name == "" {
		k.Name = k.Key
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cp := k
	g.keys[k.Key] = &cp
	return nil
}

// DeleteKey 删除 API Key（幂等；不存在不报错）。
func (g *Gateway) DeleteKey(key string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.keys, key)
	return nil
}

// ListKeys 列出 API Key（按 Name 排序；返回副本，含完整 key——控制台展示层负责脱敏）。
func (g *Gateway) ListKeys() []KeyConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]KeyConfig, 0, len(g.keys))
	for _, k := range g.keys {
		out = append(out, *k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// adapterBase 查 adapter → 基模型路由（持锁读，与 UpsertAdapter 写并发安全）。
func (g *Gateway) adapterBase(model string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	b, ok := g.cfg.Adapters[model]
	return b, ok
}

// UpsertAdapter 注册/更新 LoRA 回注：adapter 名 → 基模型路由名（基路由必须已存在）。
func (g *Gateway) UpsertAdapter(adapter, base string) error {
	if adapter == "" || base == "" {
		return fmt.Errorf("adapter 与基模型路由名必填")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.cfg.Routes[base]; !ok {
		return fmt.Errorf("基模型路由 %q 不存在（先有该路由再注册 adapter）", base)
	}
	if g.cfg.Adapters == nil {
		g.cfg.Adapters = map[string]string{}
	}
	g.cfg.Adapters[adapter] = base
	return nil
}

// DeleteAdapter 删除 adapter 回注（幂等）。
func (g *Gateway) DeleteAdapter(adapter string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.cfg.Adapters, adapter)
	return nil
}

// ListAdapters 列出 adapter → 基模型路由（副本）。
func (g *Gateway) ListAdapters() map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]string, len(g.cfg.Adapters))
	for k, v := range g.cfg.Adapters {
		out[k] = v
	}
	return out
}
