// Package gateway 实现院端轻网关（PRD F-E07）。
//
// 规则：
//  1. API Key 鉴权：多系统各自独立 Key（keys 配置），无 Key/未知 Key → 401
//  2. 按 Key 限流：滑动窗口 RPM，超限 → 429（含 Retry-After）
//  3. Token 计量：优先取上游 OpenAI usage 字段（流式取末块），无 usage 按字节估算；
//     落本地 usage.Store（断网不丢，由上报器补传云端）
//  4. 不做跨实例路由：单上游转发
package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"ai-stack/internal/usage"
)

// KeyConfig 单个系统的 Key 配置。
type KeyConfig struct {
	Key      string `yaml:"key"`       // API Key（X-API-Key 或 Bearer）
	Name     string `yaml:"name"`      // 系统名（计量记录用）
	RPMLimit int    `yaml:"rpm_limit"` // 每分钟请求上限（0 = 不限流）
}

// Config 网关配置。
type Config struct {
	Listen       string      `yaml:"listen"`        // 代理监听（如 :8000）
	StatusListen string      `yaml:"status_listen"` // 状态页监听（如 :8100）
	Upstream     string      `yaml:"upstream"`      // 引擎地址
	TenantID     string      `yaml:"tenant_id"`     // 租户（E10）
	UsageDB      string      `yaml:"usage_db"`      // 计量 SQLite 路径
	LogFile      string      `yaml:"log_file"`      // 引擎日志路径（状态页查看）
	RestartCmd   string      `yaml:"restart_cmd"`   // 状态页"一键重启"命令
	Keys         []KeyConfig `yaml:"keys"`
}

// LoadConfig 读取网关配置。
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", path, err)
	}
	if c.Listen == "" {
		c.Listen = ":8000"
	}
	if len(c.Keys) == 0 {
		return nil, fmt.Errorf("%s 未配置任何 API Key（keys 为空）", path)
	}
	seen := map[string]bool{}
	for _, k := range c.Keys {
		if k.Key == "" {
			return nil, fmt.Errorf("存在空 Key（keys[].key 必填）")
		}
		if seen[k.Key] {
			return nil, fmt.Errorf("API Key 重复: %s…（多系统必须各自独立 Key）", k.Key[:6])
		}
		seen[k.Key] = true
	}
	return &c, nil
}

// keyEntry 内部索引。
type keyEntry struct {
	cfg  KeyConfig
	hits []time.Time // 滑动窗口
}

// Gateway 轻网关。
type Gateway struct {
	cfg     *Config
	store   *usage.Store
	proxy   *httputil.ReverseProxy
	mu      sync.Mutex
	keys    map[string]*keyEntry
	nowFn   func() time.Time // 可注入（测试）
	estimat bool             // 无 usage 时按字节估算（默认开）
}

// New 创建网关。store 可为 nil（不计量的纯代理模式，测试便捷）。
func New(cfg *Config, store *usage.Store) (*Gateway, error) {
	u, err := url.Parse(cfg.Upstream)
	if err != nil {
		return nil, fmt.Errorf("upstream 无效: %w", err)
	}
	g := &Gateway{
		cfg:   cfg,
		store: store,
		keys:  map[string]*keyEntry{},
		nowFn: time.Now,
	}
	for _, k := range cfg.Keys {
		g.keys[k.Key] = &keyEntry{cfg: k}
	}
	g.proxy = httputil.NewSingleHostReverseProxy(u)
	origDir := g.proxy.Director
	g.proxy.Director = func(r *http.Request) {
		origDir(r)
		// 剥离终端鉴权头，上游只见内网请求
		r.Header.Del("X-API-Key")
		if v := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(v), "bearer ") {
			r.Header.Del("Authorization")
		}
		r.Host = u.Host
	}
	return g, nil
}

// extractKey 从请求中取 Key。
func extractKey(r *http.Request) string {
	if k := r.Header.Get("X-API-Key"); k != "" {
		return k
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func (g *Gateway) allow(e *keyEntry) (bool, time.Duration) {
	if e.cfg.RPMLimit <= 0 {
		return true, 0
	}
	now := g.nowFn()
	window := now.Add(-time.Minute)
	keep := e.hits[:0]
	for _, t := range e.hits {
		if t.After(window) {
			keep = append(keep, t)
		}
	}
	e.hits = keep
	if len(e.hits) >= e.cfg.RPMLimit {
		oldest := e.hits[0]
		sort.Slice(e.hits, func(i, j int) bool { return e.hits[i].Before(e.hits[j]) })
		oldest = e.hits[0]
		wait := time.Until(oldest.Add(time.Minute))
		if wait < 0 {
			wait = time.Second
		}
		return false, wait
	}
	e.hits = append(e.hits, now)
	return true, 0
}

// ServeHTTP 实现鉴权 + 限流 + 计量的代理。
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := extractKey(r)
	if key == "" {
		writeErr(w, http.StatusUnauthorized, "缺少 API Key（X-API-Key 或 Authorization: Bearer）")
		return
	}
	g.mu.Lock()
	e, ok := g.keys[key]
	if ok {
		if allow, wait := g.allow(e); !allow {
			g.mu.Unlock()
			w.Header().Set("Retry-After", fmt.Sprintf("%d", int(wait.Seconds())+1))
			writeErr(w, http.StatusTooManyRequests,
				fmt.Sprintf("请求超出限流（%s 每分钟上限 %d），请 %ds 后重试", e.cfg.Name, e.cfg.RPMLimit, int(wait.Seconds())+1))
			return
		}
	}
	g.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusUnauthorized, "无效 API Key")
		return
	}

	rec := &record{w: w, gw: g, start: g.nowFn()}
	rec.keyCfg = e.cfg
	g.proxy.ServeHTTP(rec, r)
	rec.finish()
}

// record 包装 ResponseWriter：透传 + 计量。
type record struct {
	w       http.ResponseWriter
	gw      *Gateway
	start   time.Time
	keyCfg  KeyConfig
	status  int
	bytes   int64
	buf     []byte // 缓存 SSE 末块 usage（限 1MiB）
	isSSE   bool
	written bool
}

func (rc *record) Header() http.Header { return rc.w.Header() }

func (rc *record) WriteHeader(code int) {
	rc.status = code
	ct := rc.w.Header().Get("Content-Type")
	if strings.Contains(ct, "text/event-stream") {
		rc.isSSE = true
	}
	rc.written = true
	rc.w.WriteHeader(code)
}

func (rc *record) Write(p []byte) (int, error) {
	if !rc.written {
		rc.status = 200
		if strings.Contains(rc.w.Header().Get("Content-Type"), "text/event-stream") {
			rc.isSSE = true
		}
		rc.written = true
	}
	rc.bytes += int64(len(p))
	if rc.isSSE && len(rc.buf) < 1<<20 {
		rc.buf = append(rc.buf, p...)
	} else if !rc.isSSE && rc.status < 300 && len(rc.buf) < 1<<20 {
		rc.buf = append(rc.buf, p...)
	}
	return rc.w.Write(p)
}

// oaiUsage 上游 usage 字段。
type oaiUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

func (rc *record) finish() {
	if rc.status == 0 {
		rc.status = 200
	}
	if rc.gw.store == nil {
		return
	}
	var u oaiUsage
	var have bool
	if rc.status < 300 && rc.isSSE {
		if v, ok := sseUsage(rc.buf); ok {
			u, have = v, true
		}
	} else if rc.status < 300 {
		var body struct {
			Usage *oaiUsage `json:"usage"`
		}
		if json.Unmarshal(rc.buf, &body) == nil && body.Usage != nil {
			u, have = *body.Usage, true
		}
	}
	if !have {
		// 无 usage：按响应字节粗估（≈4 字节/token），prompt 记 0
		u = oaiUsage{CompletionTokens: rc.bytes / 4}
	}
	ev := usage.Event{
		TenantID:        rc.gw.cfg.TenantID,
		Model:           rc.w.Header().Get("X-Model-Name"),
		APIKeyID:        rc.keyCfg.Name,
		PromptTokens:    u.PromptTokens,
		CompletionToken: u.CompletionTokens,
		Requests:        1,
	}
	if rc.status >= 400 {
		ev.ErrorCode = fmt.Sprintf("HTTP%d", rc.status)
	}
	_, _ = rc.gw.store.Append(ev)
}

// sseUsage 从 SSE 缓冲中取最后一个 usage 块（OpenAI: stream_options.include_usage 时末块带 usage）。
func sseUsage(buf []byte) (oaiUsage, bool) {
	var last oaiUsage
	found := false
	sc := bufio.NewScanner(bytes.NewReader(buf))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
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
			Usage *oaiUsage `json:"usage"`
		}
		if json.Unmarshal([]byte(payload), &body) == nil && body.Usage != nil {
			last, found = *body.Usage, true
		}
	}
	return last, found
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": codeToType(code), "code": code},
	})
}

func codeToType(code int) string {
	if code == http.StatusUnauthorized {
		return "authentication_error"
	}
	if code == http.StatusTooManyRequests {
		return "rate_limit_error"
	}
	return "gateway_error"
}

// EnsureDir 确保计量库目录存在。
func EnsureDir(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0755)
}
