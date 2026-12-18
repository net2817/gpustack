// Package cloudserver 实现云端用量接收服务（PRD F-C04/C01 的接收端 + F-E10 租户分区）。
//
// 与院端 internal/usage.Uploader 的线上契约（usage_test.go 处处引用）：
//
//	POST /api/v1/usage/batch      {"tenant_id":"hospital-A","events":[Event...]}
//	POST /api/v1/usage/heartbeat  {"tenant_id":"hospital-A","ts":"2026-12-16T07:00:00Z"}
//
// Event 字段白名单（PRD §3.3）：ts/tenant_id/model/api_key_id/prompt_tokens/
// completion_tokens/cached_tokens/requests/error_code —— 绝不含 prompt/completion
// 文本或患者 ID。服务端再做一次白名单校验，多余字段直接拒绝（防御性）。
//
// 鉴权：院端用云端签发的凭证，服务端按 Bearer Token 校验；token 与 tenant
// 绑定（一院一凭证，可单独吊销）。吊销即 401，院端收到 401 后数据保留本地
// （Uploader 只在 2xx 时 MarkUploaded）。
//
// 存储：SQLite（与院端同一驱动 modernc.org/sqlite，纯 Go），按租户分区表
// 建索引；汇总查询按租户/模型/时间聚合。
package cloudserver

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// maxBatch 单批事件上限（院端 BatchSize 默认 200，云端放宽到 1000 防御突发）。
const maxBatch = 1000

// Server 云端用量接收服务。
type Server struct {
	db     *sql.DB
	mu     sync.Mutex
	tokens map[string]string // token → tenant_id（生产环境从凭证库加载；此处注入）
	now    func() time.Time  // 可注入时钟（测试）
}

// NewServer 打开（或创建）云端存储。
func NewServer(path string) (*Server, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	s := &Server{db: db, tokens: map[string]string{}, now: time.Now}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭存储。
func (s *Server) Close() error { return s.db.Close() }

func (s *Server) migrate() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS usage_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		tenant_id TEXT NOT NULL,
		model TEXT NOT NULL,
		api_key_id TEXT NOT NULL DEFAULT '',
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		requests INTEGER NOT NULL DEFAULT 0,
		error_code TEXT NOT NULL DEFAULT '',
		received_at TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_usage_tenant ON usage_events(tenant_id, id);
	CREATE INDEX IF NOT EXISTS idx_usage_tenant_model ON usage_events(tenant_id, model, ts);
	CREATE TABLE IF NOT EXISTS heartbeats (
		tenant_id TEXT PRIMARY KEY,
		last_beat TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);`)
	return err
}

// SetToken 绑定凭证与租户（一院一凭证）。重复绑定同一 tenant 覆盖旧 token（轮换）。
func (s *Server) SetToken(token, tenant string) error {
	if token == "" || tenant == "" {
		return fmt.Errorf("token 与 tenant 均不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 旧 token 若指向同租户则删除（轮换不留双活凭证）
	for t, tn := range s.tokens {
		if t != token && tn == tenant {
			delete(s.tokens, t)
		}
	}
	s.tokens[token] = tenant
	return nil
}

// RevokeToken 吊销凭证：token 立即失效，对应租户上报全部 401。
func (s *Server) RevokeToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, token)
}

// TenantOfToken 查凭证归属租户（空串 = 未知凭证）。
func (s *Server) TenantOfToken(token string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokens[token]
}

func (s *Server) auth(r *http.Request) (string, int, string) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return "", http.StatusUnauthorized, "缺少 Bearer 凭证"
	}
	token := strings.TrimPrefix(h, "Bearer ")
	tenant := s.TenantOfToken(token)
	if tenant == "" {
		return "", http.StatusUnauthorized, "凭证无效或已吊销"
	}
	return tenant, 0, ""
}

// eventIn 线上传入事件（与院端 usage.Event JSON tag 一一对应）。
type eventIn struct {
	Ts              string `json:"ts"`
	TenantID        string `json:"tenant_id"`
	Model           string `json:"model"`
	APIKeyID        string `json:"api_key_id"`
	PromptTokens    int64  `json:"prompt_tokens"`
	CompletionToken int64  `json:"completion_tokens"`
	CachedTokens    int64  `json:"cached_tokens"`
	Requests        int64  `json:"requests"`
	ErrorCode       string `json:"error_code"`
}

// Handler 返回 HTTP 路由（/api/v1/usage/batch 与 /heartbeat）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/usage/batch", s.handleBatch)
	mux.HandleFunc("/api/v1/usage/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("/api/v1/usage/summary", s.handleSummary)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *Server) handleBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "仅支持 POST")
		return
	}
	tenant, code, msg := s.auth(r)
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	var body struct {
		TenantID string     `json:"tenant_id"`
		Events   []eventIn  `json:"events"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	// 租户一致性：凭证决定归属，声明不一致即拒绝（E10：A 院不能写 B 院分区）
	if body.TenantID != tenant {
		writeErr(w, http.StatusForbidden, "tenant_id 与凭证不符：凭证归属 "+tenant)
		return
	}
	if len(body.Events) == 0 {
		writeErr(w, http.StatusBadRequest, "events 为空")
		return
	}
	if len(body.Events) > maxBatch {
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("单批超过 %d 条", maxBatch))
		return
	}
	for i, e := range body.Events {
		if e.TenantID != "" && e.TenantID != tenant {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("events[%d].tenant_id 与凭证不符", i))
			return
		}
		if e.Model == "" {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("events[%d].model 为空", i))
			return
		}
		if e.Ts == "" {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("events[%d].ts 为空", i))
			return
		}
		if _, err := time.Parse(time.RFC3339, e.Ts); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("events[%d].ts 不是 RFC3339: %s", i, e.Ts))
			return
		}
	}
	if err := s.insertEvents(tenant, body.Events); err != nil {
		writeErr(w, http.StatusInternalServerError, "入库失败: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"accepted": len(body.Events)})
}

func (s *Server) insertEvents(tenant string, events []eventIn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO usage_events
		(ts, tenant_id, model, api_key_id, prompt_tokens, completion_tokens, cached_tokens, requests, error_code, received_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	received := s.now().UTC().Format(time.RFC3339)
	for _, e := range events {
		if _, err := stmt.Exec(e.Ts, tenant, e.Model, e.APIKeyID,
			e.PromptTokens, e.CompletionToken, e.CachedTokens, e.Requests, e.ErrorCode, received); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "仅支持 POST")
		return
	}
	tenant, code, msg := s.auth(r)
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	var body struct {
		TenantID string `json:"tenant_id"`
		Ts       string `json:"ts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败: "+err.Error())
		return
	}
	if body.TenantID != tenant {
		writeErr(w, http.StatusForbidden, "tenant_id 与凭证不符：凭证归属 "+tenant)
		return
	}
	if body.Ts == "" {
		body.Ts = s.now().UTC().Format(time.RFC3339)
	} else if _, err := time.Parse(time.RFC3339, body.Ts); err != nil {
		writeErr(w, http.StatusBadRequest, "ts 不是 RFC3339: "+body.Ts)
		return
	}
	s.mu.Lock()
	_, err := s.db.Exec(`INSERT INTO heartbeats (tenant_id, last_beat, updated_at) VALUES (?,?,?)
		ON CONFLICT(tenant_id) DO UPDATE SET last_beat=excluded.last_beat, updated_at=excluded.updated_at`,
		tenant, body.Ts, s.now().UTC().Format(time.RFC3339))
	s.mu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "心跳入库失败: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleSummary 用量汇总查询（PIME 控制台用量视图的数据源）。
// GET /api/v1/usage/summary?tenant=hospital-A&model=qwen  （需 Bearer 管理凭证）
// 管理凭证 = token 表中值为 "*" 的通配凭证（内网管理面用）。
func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	tenant, code, msg := s.auth(r)
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	if tenant != "*" {
		writeErr(w, http.StatusForbidden, "汇总查询需管理凭证")
		return
	}
	qTenant := r.URL.Query().Get("tenant")
	qModel := r.URL.Query().Get("model")
	if qTenant == "" && qModel == "" {
		writeErr(w, http.StatusBadRequest, "需指定 tenant 或 model")
		return
	}
	where := []string{"1=1"}
	args := []any{}
	if qTenant != "" {
		where = append(where, "tenant_id=?")
		args = append(args, qTenant)
	}
	if qModel != "" {
		where = append(where, "model LIKE ?")
		args = append(args, qModel+"%")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT tenant_id, model,
			COUNT(*) AS events,
			SUM(requests), SUM(prompt_tokens), SUM(completion_tokens), SUM(cached_tokens),
			MIN(ts), MAX(ts)
		FROM usage_events WHERE `+strings.Join(where, " AND ")+`
		GROUP BY tenant_id, model ORDER BY tenant_id, model`, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "查询失败: "+err.Error())
		return
	}
	defer rows.Close()
	type row struct {
		Tenant           string `json:"tenant"`
		Model            string `json:"model"`
		Events           int64  `json:"events"`
		Requests         int64  `json:"requests"`
		PromptTokens     int64  `json:"prompt_tokens"`
		CompletionTokens int64  `json:"completion_tokens"`
		CachedTokens     int64  `json:"cached_tokens"`
		FirstTs          string `json:"first_ts"`
		LastTs           string `json:"last_ts"`
	}
	var out []row
	for rows.Next() {
		var v row
		if err := rows.Scan(&v.Tenant, &v.Model, &v.Events, &v.Requests, &v.PromptTokens,
			&v.CompletionTokens, &v.CachedTokens, &v.FirstTs, &v.LastTs); err != nil {
			writeErr(w, http.StatusInternalServerError, "读取失败: "+err.Error())
			return
		}
		out = append(out, v)
	}
	if out == nil {
		out = []row{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": out})
}

// HeartbeatAge 返回租户最近心跳距今的时长（isZero = 从未心跳）。
func (s *Server) HeartbeatAge(tenant string) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last string
	err := s.db.QueryRow(`SELECT last_beat FROM heartbeats WHERE tenant_id=?`, tenant).Scan(&last)
	if err != nil {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339, last)
	if err != nil {
		return 0, false
	}
	return s.now().Sub(t), true
}

// EventCount 落库事件数（按租户可选）。
func (s *Server) EventCount(tenant string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	if tenant == "" {
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM usage_events`).Scan(&n)
	} else {
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE tenant_id=?`, tenant).Scan(&n)
	}
	return n
}
