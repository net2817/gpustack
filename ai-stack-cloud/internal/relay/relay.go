// Package relay 实现院内前置机中转服务（PRD F-E04 形态 C：relay 中转）。
//
// 定位：部署在医院内网（可访云端的前置机上），院端运行时把出站请求发给前置机，
// 前置机转发到云端控制面/网关——解决「院端不能直连云端，但前置机可以」的网络形态。
//
// 能力（最小闭环）：
//   - 反向代理：/pime/<云端路径> → cloud 端点（httputil.ReverseProxy，连接复用）
//   - 心跳透传：/pime/agent/heartbeat 原样转发（院端 agent 无感）
//   - 模型缓存登记：前置机记录最近被请求的模型（供院端间共享缓存决策；登记表 SQLite）
//   - token 校验：relay_token 文件（与院端 cloud.yaml relay.token_file 同源）缺失/不符拒绝
//   - 健康检查：/relay/healthz（云端可达性 + 本机状态）
//
// 不做：模型分发 P2P、前置机间同步（规模化触发项）。
package relay

import (
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Server 前置机中转服务。
type Server struct {
	cloudURL  string // 云端控制面地址（如 http://cloud:8090）
	token     string // relay token（与院端配置同源；空=不校验）
	db        *sql.DB
	proxies   map[string]*httputil.ReverseProxy // 按 scheme+host 缓存
	mu        sync.Mutex
	hc        *http.Client
	transport *http.Transport // 与 hc 共用（反代复用同一 TLS 配置）
}

// New 创建（迁移模型登记表）。
// caPEM 非空时：hc 与反代均信任该自签 CA（云端 HTTPS 自签是默认形态——
// 212 真机实测发现的缺口：无 CA 时 healthz 永远 degraded、反代全部失败）。
func New(cloudURL, token, dbPath string) (*Server, error) {
	return NewWithCA(cloudURL, token, dbPath, nil)
}

// NewWithCA 同 New，附加云端自签 CA（PEM）。
func NewWithCA(cloudURL, token, dbPath string, caPEM []byte) (*Server, error) {
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			_ = db.Close()
			return nil, fmt.Errorf("relay CA 证书解析失败")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	s := &Server{cloudURL: strings.TrimRight(cloudURL, "/"), token: token, db: db,
		proxies: map[string]*httputil.ReverseProxy{},
		hc:      &http.Client{Timeout: 30 * time.Second, Transport: transport},
		transport: transport}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS model_cache_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		model TEXT NOT NULL,
		requested_at TEXT NOT NULL,
		client TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_mcl_model ON model_cache_log(model, requested_at);`); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭。
func (s *Server) Close() error { return s.db.Close() }

// Handler 路由：
//
//	GET  /relay/healthz            前置机健康（含云端可达性）
//	ANY  /pime/<path>              反向代理到云端（心跳/用量/trace/网关全部透传）
//	POST /relay/cache-log          模型缓存登记（院端汇报）
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/relay/healthz", s.handleHealth)
	mux.HandleFunc("/relay/cache-log", s.handleCacheLog)
	mux.HandleFunc("/pime/", s.handleProxy)
	mux.HandleFunc("/pime", s.handleProxy)
	return mux
}

func (s *Server) checkToken(r *http.Request) bool {
	if s.token == "" {
		return true
	}
	return r.Header.Get("X-Relay-Token") == s.token
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// 云端可达性（HEAD /healthz 不存在则 GET 根）
	code := 0
	req, err := http.NewRequest(http.MethodGet, s.cloudURL+"/", nil)
	if err == nil {
		resp, err2 := s.hc.Do(req)
		if err2 == nil {
			code = resp.StatusCode
			_ = resp.Body.Close()
		}
	}
	cloudOK := code > 0
	st := 200
	if !cloudOK {
		st = 503
	}
	w.WriteHeader(st)
	_, _ = fmt.Fprintf(w, `{"status":"%s","cloud_reachable":%v,"cloud_status":%d}`,
		map[bool]string{true: "ok", false: "degraded"}[cloudOK], cloudOK, code)
}

func (s *Server) handleCacheLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "仅支持 POST", 405)
		return
	}
	if !s.checkToken(r) {
		http.Error(w, "relay token 无效", 401)
		return
	}
	var body struct {
		Model  string `json:"model"`
		Client string `json:"client"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model == "" {
		http.Error(w, "body 需 model 字段", 400)
		return
	}
	_, err := s.db.Exec(`INSERT INTO model_cache_log (model, requested_at, client) VALUES (?,?,?)`,
		body.Model, time.Now().UTC().Format(time.RFC3339), body.Client)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.WriteHeader(200)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// handleProxy 反向代理（token 校验 + 透传 + 模型登记钩子）。
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	if !s.checkToken(r) {
		http.Error(w, "relay token 无效", 401)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/pime")
	if path == "" {
		path = "/"
	}
	// 模型登记：agent heartbeat / usage batch / chat 请求里的模型名（轻量钩子：仅登记心跳与用量来源）
	if strings.HasSuffix(path, "/agent/heartbeat") || strings.HasSuffix(path, "/usage/batch") {
		// 透传由 proxy 完成；登记由 body 读取成本高，跳过（cache-log 显式端点为主）
		_ = s.db // 占位：显式 cache-log 端点承担登记
	}
	target := s.cloudURL + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	proxy := s.proxyFor(s.cloudURL)
	r.URL.Path = path
	r.URL.Host = hostOf(s.cloudURL)
	r.URL.Scheme = schemeOf(s.cloudURL)
	r.Host = hostOf(s.cloudURL)
	proxy.ServeHTTP(w, r)
	_ = target
}

func (s *Server) proxyFor(cloudURL string) *httputil.ReverseProxy {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.proxies[cloudURL]; ok {
		return p
	}
	u, _ := url.Parse(cloudURL)
	p := httputil.NewSingleHostReverseProxy(u)
	if s.transport != nil {
		p.Transport = s.transport // 自签 CA 场景：反代与 healthz 同一信任池
	}
	s.proxies[cloudURL] = p
	return p
}

// HotModels 最近 N 小时被请求的模型（前置机运维查看）。
func (s *Server) HotModels(hours int) ([]HotModel, error) {
	if hours <= 0 {
		hours = 24
	}
	cut := time.Now().UTC().Add(-time.Duration(hours) * time.Hour).Format(time.RFC3339)
	rows, err := s.db.Query(`SELECT model, COUNT(*) AS hits, MAX(requested_at) FROM model_cache_log
		WHERE requested_at>=? GROUP BY model ORDER BY hits DESC LIMIT 50`, cut)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HotModel
	for rows.Next() {
		var h HotModel
		if err := rows.Scan(&h.Model, &h.Hits, &h.LastRequested); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// HotModel 热门模型记录。
type HotModel struct {
	Model         string `json:"model"`
	Hits          int64  `json:"hits"`
	LastRequested string `json:"last_requested"`
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return u.Host
}

func schemeOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "http"
	}
	return u.Scheme
}
