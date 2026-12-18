// Package cloudgw 实现云端统一推理网关（PRD F-C04）。
//
// 规则：
//  1. OpenAI 兼容 API：/v1/chat/completions、/v1/embeddings
//  2. API Key 鉴权 + 按 Key 限流
//  3. Token 级计量：输入、输出、缓存命中（与引擎侧对账误差 < 1%）
//  4. 加权路由：一个路由名挂多个模型版本 target（weight 加权随机）
//  5. SSE 流式响应透传
//
// 计量对账（验收 <1%）：网关计量取上游 usage 字段（引擎侧口径），
// 非流式与流式末块一致；无 usage 字段时按字节估算并打标记（对账时剔除）。
package cloudgw

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"ai-stack-cloud/internal/trace"
)

// Target 路由目标（一个模型实例）。
type Target struct {
	Model  string `json:"model"`  // 上游模型名（引擎 served-model-name）
	Weight int    `json:"weight"` // 权重（0 = 不参与流量）
	URL    string `json:"url"`    // 引擎实例地址
	// Role P/D 分离角色（F-I-03，N5 提前落地）：""（默认池）/ "prefill" / "decode"。
	// 空 Role 的 target 参与**所有**请求（向后兼容：存量路由零变化）；带 Role 的
	// target 只被对应角色的请求选中——请求经 X-PIME-Role 头声明（"prefill"/"decode"）。
	// 语义对齐 router.Instance.Role（智能路由器的 P/D 标记）；网关层 v1 是
	// 确定性过滤（不做 prefix-cache/sticky——那是 router.Selector 的活）。
	Role string `json:"role,omitempty"`
}

// Route 路由名 → 多版本 targets（C08 灰度的数据基础）。
type Route struct {
	Name    string   // 业务方看到的路由名（model 参数）
	Targets []Target `json:"targets"`
}

// KeyConfig API Key。
type KeyConfig struct {
	Key               string `json:"key"`
	Name              string `json:"name"`
	Project           string `json:"project"`             // 计量归属项目（C10）
	Org               string `json:"org,omitempty"`       // 归因组织（orgusage 快照链源头；''=无组织归因）
	User              string `json:"user,omitempty"`      // 归因用户（Key 的 owner 用户名；成本明细 user 维度源头）
	RPMLimit          int    `json:"rpm_limit"`           // 每分钟请求上限（0 = 不限）
	TPMLimit          int64  `json:"tpm_limit"`           // 每分钟 token 上限（0 = 不限）
	Concurrency       int    `json:"concurrency"`         // 每 Key 并发请求上限（0 = 不限）
	MonthlyTokenQuota int64  `json:"monthly_token_quota"` // 月度 token 限额（0 = 不限；prompt+completion 累计）
	// QoS 租户契约（F-B-01，N2，对标 llm-d qos-contract 语义）：饱和时按契约行为可预期。
	//   PriorityTier 1(高)/2(中)/3(低，默认)——全局并发饱和时分层准入：低层在
	//   单租户并发上限即拒；高层可越过自己上限到 Burst（保留槽语义，直到全局
	//   硬顶 Concurrency+Burst）。Retry-After 语义沿用四维限流既有实现。
	//   QueueBound——排队上界（配合未来 admission queue；v1 只在错误体里声明）。
	QoS *QoSContract `json:"qos,omitempty"`
	// ModelAllowlist 项目级资源白名单（F-B-06，N1）：非空 = 本 Key 只能调用列出的路由/模型；
	// 越权请求 403 + 错误体带 reason（控制台审计记录于 console 层的 audit_log）。
	// 空列表 = 不限（向后兼容：存量 Key 行为零变化）。
	ModelAllowlist []string `json:"model_allowlist,omitempty"`
}

// Config 网关配置。
type Config struct {
	Keys   []KeyConfig
	Routes map[string][]Target // 路由名 → targets
	// Adapters（N-6 LoRA 回注）：adapter 名 → 基模型路由名。
	// 请求 model 命中 adapter 名时：按基模型路由选 target，上游 model 字段保持 adapter 名
	//（vLLM 原生语义：--lora-modules 注册名即请求 model）；响应回显 adapter 名，改写自然不触发。
	Adapters map[string]string
}

// Meter 计量写入接口（usage 表由 store 提供）。
type Meter interface {
	Record(ts, route, model, keyID, project string, prompt, completion, cached, requests int64, errCode string)
}

// MonthlyQuota 月度用量查询接口（限流闸门用；nil = 不检查月度限额）。
// 返回该 key 自本月 1 日 0 点（UTC）起的累计 prompt+completion token。
type MonthlyQuota interface {
	MonthTokens(keyID string) (int64, error)
}

// BillingSink 计费接口（D-计费；nil = 不计费）。参数传值避免依赖 billing 包。
type BillingSink interface {
	Charge(keyName, model string, prompt, cached, completion int64) (costUSD float64, remainMu int64, exceeded bool, err error)
	IsExceeded(keyName string) (bool, error)
}

// OrgBudgetSink 组织月度预算闸门（可选实现；nil 或未实现 = 不启用组织预算）。
// 参考官方语义：组织是计费租户维度（consumer principal），预算触顶 = 请求前 429。
type OrgBudgetSink interface {
	IsOrgExceeded(org string) (bool, error)
}

// TraceSink 请求级追踪写入接口（nil = 不追踪）。
type TraceSink interface {
	Record(s trace.Span)
	Sampled() bool
}

// Gateway 统一网关。
type Gateway struct {
	cfg     *Config
	meter   Meter
	monthly MonthlyQuota // nil = 不检查月度限额
	billing BillingSink  // nil = 不计费
	tracer  TraceSink
	mu      sync.Mutex
	keys    map[string]*KeyConfig
	hits    map[string][]time.Time
	// TPM 滑动窗口：key → [(时刻, tokens)]（finish 时扣账）
	tokenHits map[string][]tokenHit
	// 每 Key 在途请求计数（并发上限）
	inflight map[string]int
	proxies  map[string]*httputil.ReverseProxy // 上游 URL → 代理（连接复用）
	// canary 灰度叠加层（多部署灰度接线）：路由名 → 灰度 model → 份额%。
	// 由 SetRouteWeights 登记基线 targets 中不存在的 model（= 独立 Deployment）；
	// pickTarget 抽中份额时委托到灰度 model 自己的路由。与 cfg.Routes 同持 g.mu。
	canary map[string]map[string]*canaryEntry
	nowFn  func() time.Time
	rng    *rand.Rand
}

// tokenHit 单次请求的 token 消耗记录（TPM 窗口扣账）。
type tokenHit struct {
	at     time.Time
	tokens int64
}

// WithMonthlyQuota 挂接月度限额闸门（nil 恢复不检查）。返回 g 便链式。
func (g *Gateway) WithMonthlyQuota(m MonthlyQuota) *Gateway {
	g.monthly = m
	return g
}

// WithBilling 挂接计费（nil 恢复不计费）。返回 g 便链式。
func (g *Gateway) WithBilling(b BillingSink) *Gateway {
	g.billing = b
	return g
}

// New 创建网关。
// Routes 允许为空：Deployment 控制器可在运行期经 SetRouteTargets 动态挂路由（部署即路由）。
func New(cfg *Config, meter Meter) (*Gateway, error) {
	if cfg.Routes == nil {
		cfg.Routes = map[string][]Target{}
	}
	g := &Gateway{
		cfg:       cfg,
		meter:     meter,
		keys:      map[string]*KeyConfig{},
		hits:      map[string][]time.Time{},
		tokenHits: map[string][]tokenHit{},
		inflight:  map[string]int{},
		proxies:   map[string]*httputil.ReverseProxy{},
		nowFn:     time.Now,
		rng:       rand.New(rand.NewSource(time.Now().UnixNano())),
	}
	seen := map[string]bool{}
	for _, k := range cfg.Keys {
		if k.Key == "" {
			return nil, fmt.Errorf("存在空 API Key")
		}
		if seen[k.Key] {
			return nil, fmt.Errorf("API Key 重复: %s…", k.Key[:min(6, len(k.Key))])
		}
		seen[k.Key] = true
		g.keys[k.Key] = &k
	}
	for name, adapterBase := range cfg.Adapters {
		if _, ok := cfg.Routes[adapterBase]; !ok {
			return nil, fmt.Errorf("adapter %s 指向的基模型路由 %q 不存在", name, adapterBase)
		}
	}
	for name, targets := range cfg.Routes {
		total := 0
		for _, t := range targets {
			if t.Weight < 0 {
				return nil, fmt.Errorf("路由 %s 存在负权重", name)
			}
			if _, err := url.Parse(t.URL); err != nil {
				return nil, fmt.Errorf("路由 %s 的 target URL 无效: %w", name, err)
			}
			if t.Weight > 0 {
				total += t.Weight
			}
		}
		if total == 0 {
			return nil, fmt.Errorf("路由 %s 无正权重 target（全 0 权重 = 不可用）", name)
		}
	}
	return g, nil
}

// WithTracer 挂接请求级追踪（N-5；nil 恢复无追踪）。返回 g 便链式。
func (g *Gateway) WithTracer(t TraceSink) *Gateway {
	g.tracer = t
	return g
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (g *Gateway) proxyFor(targetURL string) *httputil.ReverseProxy {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p, ok := g.proxies[targetURL]; ok {
		return p
	}
	u, _ := url.Parse(targetURL)
	p := httputil.NewSingleHostReverseProxy(u)
	orig := p.Director
	p.Director = func(r *http.Request) {
		orig(r)
		r.Host = u.Host
		r.Header.Del("X-API-Key")
		if v := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(v), "bearer ") {
			r.Header.Del("Authorization")
		}
	}
	g.proxies[targetURL] = p
	return p
}

// pickTarget 加权随机选 target（权重越大流量占比越高）。
// 整体持 g.mu：map 并发读写会 panic，且 rng 非并发安全（-race 实测）。
// 返回 target 的拷贝（热更写者持同一把锁，调用方拿到的是快照值）。
func (g *Gateway) pickTarget(route string) (*Target, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pickTargetLocked(route, true)
}

// pickTargetRole 角色感知选路（F-I-03）：wantRole 非空时先在 Role 匹配的 target
// 中选；无匹配（该池为空）回落默认池（prefill/decode 池未就绪时服务连续性优先，
// 对齐灰度回落语义）。wantRole 空 = 全池（Role 空 target 优先，带 Role 的跳过——
// 普通 Chat 请求不应打到 prefill-only 实例）。
func (g *Gateway) pickTargetRole(route, wantRole string) (*Target, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	targets, ok := g.cfg.Routes[route]
	if !ok {
		return nil, fmt.Errorf("路由 %q 不存在", route)
	}
	elig := func(t Target) bool {
		if wantRole == "" {
			return t.Role == "" // 默认请求只用默认池
		}
		return t.Role == wantRole || (t.Role == "" && !hasRoleTarget(targets))
	}
	filtered := make([]Target, 0, len(targets))
	for _, t := range targets {
		if elig(t) && t.Weight > 0 {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 {
		// 池空回落默认池（无 Role target）——服务连续性优先；不是随机全池
		//（全池会抽中其他角色实例——decode 请求打到 prefill-only 实例无意义）
		if wantRole != "" {
			var base []Target
			for _, t := range targets {
				if t.Role == "" && t.Weight > 0 {
					base = append(base, t)
				}
			}
			if len(base) > 0 {
				total := 0
				for i := range base {
					total += base[i].Weight
				}
				r := g.rng.Intn(total)
				for i := range base {
					r -= base[i].Weight
					if r < 0 {
						t := base[i]
						return &t, nil
					}
				}
				t := base[len(base)-1]
				return &t, nil
			}
		}
		return nil, fmt.Errorf("路由 %q 无可用 target", route)
	}
	total := 0
	for i := range filtered {
		total += filtered[i].Weight
	}
	r := g.rng.Intn(total)
	for i := range filtered {
		r -= filtered[i].Weight
		if r < 0 {
			t := filtered[i]
			return &t, nil
		}
	}
	t := filtered[len(filtered)-1]
	return &t, nil
}

// hasRoleTarget targets 中是否存在带 Role 的 target（决定默认 target 是否兜底角色请求）。
func hasRoleTarget(targets []Target) bool {
	for _, t := range targets {
		if t.Role != "" {
			return true
		}
	}
	return false
}

// pdRole F-I-03：请求的 P/D 角色（X-PIME-Role 头，"prefill"/"decode"；空=默认池）。
// 语义对齐 router.Instance.Role；非法值按空处理（不拒请求——角色是优化不是契约）。
func pdRole(r *http.Request) string {
	role := strings.ToLower(strings.TrimSpace(r.Header.Get("X-PIME-Role")))
	if role != "prefill" && role != "decode" {
		return ""
	}
	return role
}

// pickTargetLocked 选路主体（须持 g.mu 调用）。
// allowCanary：是否允许灰度叠加抽取（入口路由 true；灰度委托目标路由 false——
// 其 targets 即 Deployment 纯副本集，且委托深度固定 1，杜绝成环）。
func (g *Gateway) pickTargetLocked(route string, allowCanary bool) (*Target, error) {
	// 灰度叠加：先按份额抽取，抽中 → 委托到灰度 Deployment 自己的路由（活的副本集）。
	// 委托目标不可用（不存在/无正权重 target/自引用）→ 回落基线（服务连续性优先；
	// 灰度侧无实例 → 流量全落基线 → 观察窗样本不足 → 发布门禁按失败兜底闭环）。
	if allowCanary {
		if model := g.pickCanary(route); model != "" && model != route {
			if t, err := g.pickTargetLocked(model, false); err == nil {
				return t, nil
			}
		}
	}
	targets, ok := g.cfg.Routes[route]
	if !ok {
		return nil, fmt.Errorf("路由 %q 不存在", route)
	}
	total := 0
	for i := range targets {
		total += targets[i].Weight
	}
	if total == 0 {
		return nil, fmt.Errorf("路由 %q 无可用 target", route)
	}
	r := g.rng.Intn(total)
	for i := range targets {
		r -= targets[i].Weight
		if r < 0 {
			t := targets[i]
			return &t, nil
		}
	}
	t := targets[len(targets)-1]
	return &t, nil
}

func (g *Gateway) authKey(r *http.Request) (*KeyConfig, string) {
	key := r.Header.Get("X-API-Key")
	if key == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			key = strings.TrimSpace(auth[7:])
		}
	}
	if key == "" {
		return nil, "缺少 API Key（X-API-Key 或 Authorization: Bearer）"
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	k, ok := g.keys[key]
	if !ok {
		return nil, "无效 API Key"
	}
	if k.RPMLimit > 0 {
		now := g.nowFn()
		win := now.Add(-time.Minute)
		keep := g.hits[key][:0]
		for _, t := range g.hits[key] {
			if t.After(win) {
				keep = append(keep, t)
			}
		}
		if len(keep) >= k.RPMLimit {
			sort.Slice(keep, func(i, j int) bool { return keep[i].Before(keep[j]) })
			wait := time.Until(keep[0].Add(time.Minute))
			g.hits[key] = keep
			return nil, fmt.Sprintf("限流（%s 每分钟 %d），请 %ds 后重试", k.Name, k.RPMLimit, int(wait.Seconds())+1)
		}
		g.hits[key] = append(keep, now)
	}
	// TPM：滑动窗口 token 扣账在 finish；此处检查窗口内累计是否已超限
	if k.TPMLimit > 0 {
		now := g.nowFn()
		win := now.Add(-time.Minute)
		var sum int64
		keep := g.tokenHits[key][:0]
		for _, th := range g.tokenHits[key] {
			if th.at.After(win) {
				keep = append(keep, th)
				sum += th.tokens
			}
		}
		g.tokenHits[key] = keep
		if sum >= k.TPMLimit {
			wait := time.Minute
			if len(keep) > 0 {
				earliest := keep[0].at
				for _, th := range keep {
					if th.at.Before(earliest) {
						earliest = th.at
					}
				}
				wait = earliest.Add(time.Minute).Sub(now)
			}
			return nil, fmt.Sprintf("TPM 限流（%s 每分钟 %d tokens），请 %ds 后重试", k.Name, k.TPMLimit, int(wait.Seconds())+1)
		}
	}
	// 每 Key 并发上限（F-B-01 分层语义）：普通层到上限即拒；高层（tier=1）可进
	// 保留槽到 Concurrency+Burst（饱和时高优先级 P99 不劣化的机制基础）。
	if cap := k.qosBurstCap(); cap > 0 && g.inflight[key] >= cap {
		if k.QoS != nil && k.QoS.PriorityTier == 1 && k.QoS.Burst > 0 {
			return nil, fmt.Sprintf("并发上限（%s tier%d 契约 %d+突发 %d 已满），请稍后重试", k.Name, k.QoS.PriorityTier, k.Concurrency, k.QoS.Burst)
		}
		return nil, fmt.Sprintf("并发上限（%s 最多 %d 个同时请求），请稍后重试", k.Name, k.Concurrency)
	}
	g.inflight[key]++
	return k, ""
}

// QoSContract 租户 QoS 契约（F-B-01）。
type QoSContract struct {
	PriorityTier int `json:"priority_tier"`         // 1=高 2=中 3=低（默认；值越低优先级越高）
	Burst        int `json:"burst,omitempty"`       // 高层饱和时可超并发上限的保留槽数（0=不超）
	QueueBound   int `json:"queue_bound,omitempty"` // 排队上界（v1 声明性；admission queue P2 接线）
}

// qosBurstCap 单 Key 有效并发硬顶 = Concurrency + Burst（仅高层生效）。
func (k *KeyConfig) qosBurstCap() int {
	base := k.Concurrency
	if base <= 0 {
		base = 0 // 不限并发的 Key 不参与分层（无饱和语义可谈）
	}
	if k.QoS != nil && k.QoS.PriorityTier == 1 && k.QoS.Burst > 0 {
		return base + k.QoS.Burst
	}
	return base
}

// modelAllowed 白名单判定：精确匹配 adapter 名或基路由名（LoRA 请求两个名字任一命中即放行）。
func modelAllowed(list []string, model string) bool {
	for _, m := range list {
		if m == model {
			return true
		}
	}
	return false
}

// ServeHTTP 入口。
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/embeddings" {
		writeErr(w, 404, fmt.Sprintf("仅支持 OpenAI 兼容端点 /v1/chat/completions 与 /v1/embeddings，收到 %s", r.URL.Path))
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, 405, "仅支持 POST")
		return
	}
	kc, errMsg := g.authKey(r)
	if kc == nil {
		code := 401
		if strings.HasPrefix(errMsg, "限流") || strings.HasPrefix(errMsg, "TPM") || strings.HasPrefix(errMsg, "并发上限") {
			code = 429
			w.Header().Set("Retry-After", "60")
		}
		writeErr(w, code, errMsg)
		return
	}
	// authKey 已 +1 在途计数：后续任何早退路径都必须释放
	defer func() { g.mu.Lock(); g.inflight[kc.Key]--; g.mu.Unlock() }()
	// 组织月度预算硬闸门（orgusage 注入且 Key 带 org 归因）：触顶 429（月初随聚合自然重置）
	if g.billing != nil && kc.Org != "" {
		if obs, ok := g.billing.(OrgBudgetSink); ok {
			orgExceeded, oerr := obs.IsOrgExceeded(kc.Org)
			if oerr == nil && orgExceeded {
				w.Header().Set("Retry-After", "3600")
				writeErr(w, 429, "组织月度预算已触顶（"+kc.Org+"），请联系管理员调整预算")
				return
			}
		}
	}
	// 计费超额闸门（billing 配置且 Key 有额度记录）：超额 429
	if g.billing != nil {
		exceeded, berr := g.billing.IsExceeded(kc.Name)
		if berr == nil && exceeded {
			w.Header().Set("Retry-After", "3600")
			writeErr(w, 429, "额度已耗尽（"+kc.Name+"），请充值后重试")
			return
		}
	}
	// 月度限额闸门（MonthlyQuota 注入时）：本月累计 token 超限则拒绝（429，月初自动重置）
	if kc.MonthlyTokenQuota > 0 && g.monthly != nil {
		// 月度口径与 usage 表一致：按 Key 名（meter.Record 存 kc.Name）
		used, err := g.monthly.MonthTokens(kc.Name)
		if err == nil && used >= kc.MonthlyTokenQuota {
			w.Header().Set("Retry-After", "3600")
			writeErr(w, 429, fmt.Sprintf("月度限额（%s 本月 %d/%d tokens），下月或调整配额后恢复", kc.Name, used, kc.MonthlyTokenQuota))
			return
		}
	}

	// 读业务方请求体：取 model（路由名）与 stream 标记
	body, err := readBody(r)
	if err != nil {
		writeErr(w, 400, "读取请求体失败: "+err.Error())
		return
	}
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
		User   string `json:"user"` // F-I-04 会话回退标识（OpenAI 语义的 end-user；X-PIME-Session 头优先）
	}
	if json.Unmarshal(body, &req) != nil || req.Model == "" {
		writeErr(w, 400, "请求体缺少 model（路由名）或不是合法 JSON")
		return
	}
	// N-6 LoRA 回注：model 命中 adapter 名 → 按基模型路由选 target；
	// 上游 model 字段保持 adapter 名（vLLM --lora-modules 注册名语义），
	// 响应回显 adapter 名，rewriteModel（按基模型名匹配）自然不触发。
	routeName := req.Model
	baseRoute, isAdapter := g.adapterBase(req.Model)
	if isAdapter {
		routeName = baseRoute
	}
	// F-B-06 项目级资源白名单（N1）：allowlist 非空时，请求的 model（含 adapter 名）
	// 必须在列表内，否则 403 + 结构化错误体（审计由 console 层 audit_log 记录）。
	if len(kc.ModelAllowlist) > 0 && !modelAllowed(kc.ModelAllowlist, req.Model) {
		writeErr(w, 403, fmt.Sprintf("模型 %q 不在项目 %q 的 allowlist 内（F-B-06 拒绝并审计）", req.Model, kc.Project))
		return
	}
	target, err := g.pickTargetRole(routeName, pdRole(r))
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}

	// 重写 model 为上游 served-model-name（响应改写回路由名由 recorder 完成）
	m := map[string]any{}
	_ = json.Unmarshal(body, &m)
	if isAdapter {
		m["model"] = req.Model
	} else {
		m["model"] = target.Model
	}
	rewritten, _ := json.Marshal(m)

	// 请求级追踪（N-5）：生成 trace_id 透传上游（采样通过才记录 span，头始终透传便于客户端关联）
	traceID := trace.NewTraceID()
	sampled := g.tracer != nil && g.tracer.Sampled()
	if sampled {
		r.Header.Set("X-PIME-Trace-ID", traceID)
		// W3C traceparent（vLLM/SGLang OTel 标准传播头；span_id 取 trace_id 后 16 hex）
		// ——引擎侧 OTel 据此生成 span 并与网关 trace_id 关联（D1）
		r.Header.Set("traceparent", "00-"+traceID+"-"+traceID[len(traceID)-16:]+"-01")
	}
	proxy := g.proxyFor(target.URL)
	r.Body = io.NopCloser(bytes.NewReader(rewritten))
	r.ContentLength = int64(len(rewritten))
	r.Header.Set("Content-Length", fmt.Sprint(len(rewritten)))

	// 响应头透传 trace_id（必须在 WriteHeader 之前设置）
	if sampled {
		w.Header().Set("X-PIME-Trace-ID", traceID)
	}

	// F-I-04 会话标识：X-PIME-Session 头 > 请求体 user > 空（无会话语义）
	sessionID := r.Header.Get("X-PIME-Session")
	if sessionID == "" {
		sessionID = req.User
	}
	rec := &recorder{w: w, g: g, target: target, route: req.Model, kc: kc, start: g.nowFn(), isStream: req.Stream,
		traceID: traceID, sampled: sampled, sessionID: sessionID}
	proxy.ServeHTTP(rec, r)
	rec.finish()
}

// recorder 响应记录：透传 + 抓 usage（非流式 body / SSE 末块）+ 响应 model 改写回路由名 + TTFT/trace。
type recorder struct {
	w         http.ResponseWriter
	g         *Gateway
	target    *Target
	route     string
	kc        *KeyConfig
	sessionID string // F-I-04 会话标识（空=无）
	start     time.Time
	isStream  bool
	status    int
	buf       []byte // 1MiB 内缓存（抓 usage / 改写 model）
	pending   []byte // rewriteModel 跨块挂起
	flushed   bool
	// N-5 请求级追踪
	traceID   string
	sampled   bool
	firstByte time.Time // 首 token/首响应块到达（TTFT）
}

func (rc *recorder) Header() http.Header { return rc.w.Header() }

func (rc *recorder) WriteHeader(code int) {
	rc.status = code
	if strings.Contains(rc.w.Header().Get("Content-Type"), "text/event-stream") {
		rc.isStream = true
	}
	// 模型名改写会改变 body 长度（rewritten≠上游原始长度），上游透传的 Content-Length 不再成立：
	// 写出字节数 > 声明值时 Go net/http 会中止整个响应（客户端收到 0 字节 + IncompleteRead）。
	// 非流式改为删长度走 chunked；流式 SSE 本就 chunked 不受影响。
	if !rc.isStream {
		rc.w.Header().Del("Content-Length")
	}
	rc.w.WriteHeader(code)
}

func (rc *recorder) Write(p []byte) (int, error) {
	if rc.status == 0 {
		rc.status = 200
		if strings.Contains(rc.w.Header().Get("Content-Type"), "text/event-stream") {
			rc.isStream = true
		}
	}
	if rc.firstByte.IsZero() {
		rc.firstByte = rc.g.nowFn() // TTFT：首个响应字节到达（流式=首 chunk，非流式=整个 body）
	}
	if len(rc.buf) < 1<<20 {
		rc.buf = append(rc.buf, p...)
	}
	out := rc.rewriteModel(p)
	if len(out) > 0 {
		_, _ = rc.w.Write(out)
	}
	// 挂起字节在内部缓冲，必须返回 len(p)（io.Writer 契约；短写会让 ReverseProxy 视为拷贝错误而中止）
	return len(p), nil
}

// rewriteModel 把响应中的上游模型名改写回路由名（C08 契约：业务方无感知）。
// 字节级替换 + 尾部挂起，处理 SSE 分块切断匹配串的情况；挂起部分随下一块或 finish 写出。
func (rc *recorder) rewriteModel(p []byte) []byte {
	from := []byte("\"model\":\"" + rc.target.Model + "\"")
	to := []byte("\"model\":\"" + rc.route + "\"")
	data := append(rc.pending, p...)
	rc.pending = rc.pending[:0]

	var out []byte
	for {
		idx := bytes.Index(data, from)
		if idx < 0 {
			cut := 0 // data 尾部与 from 前缀的最长重合
			for k := len(from) - 1; k > 0; k-- {
				if k > len(data) {
					continue
				}
				if bytes.Equal(data[len(data)-k:], from[:k]) {
					cut = k
					break
				}
			}
			out = append(out, data[:len(data)-cut]...)
			rc.pending = append(rc.pending, data[len(data)-cut:]...)
			break
		}
		out = append(out, data[:idx]...)
		out = append(out, to...)
		data = data[idx+len(from):]
	}
	return out
}

func (rc *recorder) finish() {
	// 冲刷改写挂起字节（最后一块的尾部若永远等不到匹配，原样写出）
	if len(rc.pending) > 0 {
		_, _ = rc.w.Write(rc.pending)
		rc.pending = rc.pending[:0]
	}
	if rc.status == 0 {
		rc.status = 200
	}
	now := rc.g.nowFn()
	// N-5：请求级 trace（采样通过才记录；TTFT=首字节-开始；decode=完成-TTFT）
	if rc.sampled && rc.g.tracer != nil {
		totalMs := float64(now.Sub(rc.start).Microseconds()) / 1000
		ttftMs := totalMs
		decodeMs := 0.0
		if !rc.firstByte.IsZero() {
			ttftMs = float64(rc.firstByte.Sub(rc.start).Microseconds()) / 1000
			decodeMs = float64(now.Sub(rc.firstByte).Microseconds()) / 1000
		}
		errCode := ""
		if rc.status >= 400 {
			errCode = fmt.Sprintf("HTTP%d", rc.status)
		}
		var prompt, completion, cached int64
		estimated := false
		if rc.status < 300 {
			if rc.isStream {
				prompt, completion, cached, estimated = sseUsage(rc.buf)
			} else {
				var body struct {
					Usage *struct {
						PromptTokens        int64 `json:"prompt_tokens"`
						CompletionTokens    int64 `json:"completion_tokens"`
						PromptTokensDetails *struct {
							CachedTokens int64 `json:"cached_tokens"`
						} `json:"prompt_tokens_details"`
					} `json:"usage"`
				}
				if json.Unmarshal(rc.buf, &body) == nil && body.Usage != nil {
					prompt = body.Usage.PromptTokens
					completion = body.Usage.CompletionTokens
					if body.Usage.PromptTokensDetails != nil {
						cached = body.Usage.PromptTokensDetails.CachedTokens
					}
				} else {
					estimated = true
					completion = int64(len(rc.buf)) / 4
				}
			}
		} else {
			estimated = true
		}
		rc.g.tracer.Record(trace.Span{
			TraceID: rc.traceID, TS: rc.start.UTC().Format(time.RFC3339),
			Route: rc.route, Model: rc.target.Model, KeyID: rc.kc.Name, Project: rc.kc.Project,
			Status: rc.status, Stream: rc.isStream,
			TTFTMs: ttftMs, PrefillMs: ttftMs, DecodeMs: decodeMs, TotalMs: totalMs,
			PromptTok: prompt, CompTok: completion, CachedTok: cached, Estimated: estimated,
			ErrCode: errCode, SessionID: rc.sessionID, Org: rc.kc.Org, User: rc.kc.User,
		})
	}
	if rc.g.meter == nil {
		return
	}
	var prompt, completion, cached int64
	estimated := false
	if rc.status < 300 {
		if rc.isStream {
			prompt, completion, cached, estimated = sseUsage(rc.buf)
		} else {
			var body struct {
				Usage *struct {
					PromptTokens        int64 `json:"prompt_tokens"`
					CompletionTokens    int64 `json:"completion_tokens"`
					PromptTokensDetails *struct {
						CachedTokens int64 `json:"cached_tokens"`
					} `json:"prompt_tokens_details"`
				} `json:"usage"`
			}
			if json.Unmarshal(rc.buf, &body) == nil && body.Usage != nil {
				prompt = body.Usage.PromptTokens
				completion = body.Usage.CompletionTokens
				if body.Usage.PromptTokensDetails != nil {
					cached = body.Usage.PromptTokensDetails.CachedTokens
				}
			} else {
				estimated = true
				completion = int64(len(rc.buf)) / 4
			}
		}
	} else {
		estimated = true
	}
	_ = estimated // 对账时按"有无 usage 字段"区分；此处仅计量
	errCode := ""
	if rc.status >= 400 {
		errCode = fmt.Sprintf("HTTP%d", rc.status)
	}
	// TPM 扣账：成功响应按实际 usage；失败/估算也计 token（窗口防刷）
	if rc.kc.TPMLimit > 0 {
		now := rc.g.nowFn()
		rc.g.mu.Lock()
		rc.g.tokenHits[kcKeyOf(rc.kc)] = append(rc.g.tokenHits[kcKeyOf(rc.kc)], tokenHit{at: now, tokens: prompt + completion})
		rc.g.mu.Unlock()
	}
	rc.g.meter.Record(
		rc.g.nowFn().UTC().Format(time.RFC3339),
		rc.route, rc.target.Model, rc.kc.Name, rc.kc.Project,
		prompt, completion, cached, 1, errCode)
	// 计费扣费（billing 配置时；成本=costUSD 按 usage 与价格表计算）
	if rc.g.billing != nil {
		costUSD, remainMu, exceeded, berr := rc.g.billing.Charge(rc.kc.Name, rc.route, prompt, cached, completion)
		if berr != nil {
			log.Printf("[billing] 计费失败 key=%s route=%s: %v", rc.kc.Name, rc.route, berr)
		} else if costUSD > 0 {
			log.Printf("[billing] key=%s route=%s cost=%.6f$ remain=%.2f$ exceeded=%v",
				rc.kc.Name, rc.route, costUSD, float64(remainMu)/1e6, exceeded)
		}
	}
}

// kcKeyOf 取 KeyConfig 的原始 key（tokenHits 按 key 索引；meter 用 Name）。
func kcKeyOf(k *KeyConfig) string { return k.Key }

// sseUsage 从 SSE 缓冲取末块 usage。
func sseUsage(buf []byte) (prompt, completion, cached int64, estimated bool) {
	sc := bufio.NewScanner(bytes.NewReader(buf))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	found := false
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var body struct {
			Usage *struct {
				PromptTokens        int64 `json:"prompt_tokens"`
				CompletionTokens    int64 `json:"completion_tokens"`
				PromptTokensDetails *struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(payload), &body) == nil && body.Usage != nil {
			prompt, completion, cached = body.Usage.PromptTokens, body.Usage.CompletionTokens, 0
			if body.Usage.PromptTokensDetails != nil {
				cached = body.Usage.PromptTokensDetails.CachedTokens
			}
			found = true
		}
	}
	if !found {
		estimated = true
		completion = int64(len(buf)) / 4
	}
	return
}

// readBody 读取并还原请求体（转发需要重读）。
func readBody(r *http.Request) ([]byte, error) {
	defer func() { _ = r.Body.Close() }()
	buf := bytes.NewBuffer(nil)
	if _, err := buf.ReadFrom(r.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "gateway_error", "code": code},
	})
}
