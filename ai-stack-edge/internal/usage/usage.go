// Package usage 实现用量采集与上报（PRD F-E03 / F-E10）。
//
// 规则：
//  1. 用量数据先写本地 SQLite，再异步批量上报云端（断网不丢，恢复后补传）
//  2. 在线模式：上报用量 + 周期心跳；离线模式：只留本地，可导出 CSV
//  3. 模式切换不丢数据：存储与模式无关，切换只是启停上报器
//  4. 租户隔离：所有记录带租户标识（来自云端签发的 identity.yaml，不可自生成）；
//     凭证吊销后停止上报，本地数据保留；按租户查询天然分区
package usage

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // 纯 Go SQLite（E09 要求静态编译，无 CGO）
)

// Event 单条用量事件（PRD §3.3：字段白名单，绝不含 prompt/completion/患者 ID）。
type Event struct {
	Ts              string `json:"ts"`                        // UTC 时间
	TenantID        string `json:"tenant_id"`                 // 租户（E10）
	Model           string `json:"model"`                     // 模型名
	APIKeyID        string `json:"api_key_id"`                // 调用方 Key 标识
	PromptTokens    int64  `json:"prompt_tokens"`             // 输入 token
	CompletionToken int64  `json:"completion_tokens"`         // 输出 token
	CachedTokens    int64  `json:"cached_tokens,omitempty"`   // 缓存命中 token
	Requests        int64  `json:"requests"`                  // 请求数
	ErrorCode       string `json:"error_code,omitempty"`      // 失败原因码（非内容）
}

// Store 本地用量存储。
type Store struct {
	db *sql.DB
	mu sync.Mutex
}

// OpenStore 打开（或创建）SQLite 存储。
func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS usage_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		tenant_id TEXT NOT NULL,
		model TEXT NOT NULL,
		api_key_id TEXT NOT NULL,
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		requests INTEGER NOT NULL DEFAULT 1,
		error_code TEXT NOT NULL DEFAULT '',
		uploaded INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_usage_uploaded ON usage_events(uploaded);
	CREATE INDEX IF NOT EXISTS idx_usage_tenant ON usage_events(tenant_id);`)
	return err
}

// Close 关闭存储。
func (s *Store) Close() error { return s.db.Close() }

// Append 写入一条用量（先写本地，同步落盘）。
func (s *Store) Append(e Event) (int64, error) {
	if e.TenantID == "" {
		return 0, fmt.Errorf("租户为空，拒绝记录（identity.yaml 必须存在且由云端签发）")
	}
	if e.Ts == "" {
		e.Ts = time.Now().UTC().Format(time.RFC3339)
	}
	if e.Requests == 0 {
		e.Requests = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`INSERT INTO usage_events
		(ts, tenant_id, model, api_key_id, prompt_tokens, completion_tokens, cached_tokens, requests, error_code)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		e.Ts, e.TenantID, e.Model, e.APIKeyID, e.PromptTokens, e.CompletionToken, e.CachedTokens, e.Requests, e.ErrorCode)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// row is 内部行表示。
type row struct {
	id      int64
	event   Event
}

const selectCols = `id, ts, tenant_id, model, api_key_id, prompt_tokens, completion_tokens, cached_tokens, requests, error_code`

func scanRow(scan func(...any) error) (row, error) {
	var r row
	err := scan(&r.id, &r.event.Ts, &r.event.TenantID, &r.event.Model, &r.event.APIKeyID,
		&r.event.PromptTokens, &r.event.CompletionToken, &r.event.CachedTokens, &r.event.Requests, &r.event.ErrorCode)
	return r, err
}

// Pending 取未上报的行（按 id 升序，最多 limit 条）。
func (s *Store) Pending(limit int) ([]row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+selectCols+` FROM usage_events WHERE uploaded=0 ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		r, err := scanRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkUploaded 标记已上报。
func (s *Store) MarkUploaded(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idsStr := strings.Trim(strings.Join(strings.Fields(fmt.Sprint(ids)), ","), "[]")
	_, err := s.db.Exec(`UPDATE usage_events SET uploaded=1 WHERE id IN (` + idsStr + `)`)
	return err
}

// PendingCount 未上报条数。
func (s *Store) PendingCount() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_events WHERE uploaded=0`).Scan(&n)
	return n, err
}

// ByTenant 返回某租户的全部记录（E10 分区查询）。
func (s *Store) ByTenant(tenant string) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+selectCols+` FROM usage_events WHERE tenant_id=? ORDER BY id`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		r, err := scanRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r.event)
	}
	return out, rows.Err()
}

// ExportCSV 导出某租户用量为 CSV（离线模式导出，PRD F-E03）。
func (s *Store) ExportCSV(tenant, path string) (int, error) {
	events, err := s.ByTenant(tenant)
	if err != nil {
		return 0, err
	}
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"ts", "tenant_id", "model", "api_key_id", "prompt_tokens", "completion_tokens", "cached_tokens", "requests", "error_code"})
	for _, e := range events {
		_ = w.Write([]string{e.Ts, e.TenantID, e.Model, e.APIKeyID,
			fmt.Sprint(e.PromptTokens), fmt.Sprint(e.CompletionToken), fmt.Sprint(e.CachedTokens), fmt.Sprint(e.Requests), e.ErrorCode})
	}
	w.Flush()
	return len(events), w.Error()
}

// ---------- 上报器 ----------

// UploaderConfig 上报器配置。
type UploaderConfig struct {
	Endpoint        string        // 云端用量接收地址（如 https://cloud/api/v1/usage）
	TenantID        string        // 租户（来自凭证）
	Token           string        // 云端签发的 Bearer 凭证（空 = 不携带鉴权头，本地测试用）
	HeartbeatEvery  time.Duration // 心跳周期（0 = 不心跳）
	FlushEvery      time.Duration // 上报周期
	BatchSize       int           // 每批最大条数
	RevokedFileName string        // 吊销清单文件路径（云端下发；存在且含本租户即停止上报）
}

// Uploader 异步上报器：断网续传 + 心跳 + 吊销感知。
type Uploader struct {
	cfg   UploaderConfig
	store *Store
	hc    *http.Client

	stop chan struct{}
	done chan struct{}
}

// NewUploader 创建上报器（未启动）。
func NewUploader(store *Store, cfg UploaderConfig) *Uploader {
	if cfg.FlushEvery <= 0 {
		cfg.FlushEvery = 10 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 200
	}
	return &Uploader{
		cfg:   cfg,
		store: store,
		hc:    &http.Client{Timeout: 10 * time.Second},
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
}

// Start 启动上报循环。
func (u *Uploader) Start() {
	go u.loop()
}

// Stop 停止上报循环（等待退出）。
func (u *Uploader) Stop() {
	close(u.stop)
	<-u.done
}

func (u *Uploader) loop() {
	defer close(u.done)
	hbTick := time.NewTicker(orDefault(u.cfg.HeartbeatEvery, time.Hour))
	defer hbTick.Stop()
	flushTick := time.NewTicker(u.cfg.FlushEvery)
	defer flushTick.Stop()

	u.flushOnce() // 启动即补传历史积压（断网续传）
	for {
		select {
		case <-u.stop:
			return
		case <-flushTick.C:
			u.flushOnce()
		case <-hbTick.C:
			u.heartbeatOnce()
		}
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// revoked 检查吊销清单（E10：凭证可单独吊销）。
func (u *Uploader) revoked() bool {
	if u.cfg.RevokedFileName == "" {
		return false
	}
	raw, err := os.ReadFile(u.cfg.RevokedFileName)
	if err != nil {
		return false // 清单不存在 = 无吊销
	}
	var list struct {
		Revoked []string `json:"revoked"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return false
	}
	for _, t := range list.Revoked {
		if t == u.cfg.TenantID {
			return true
		}
	}
	return false
}

// postJSON 带鉴权头的 POST（Token 为空时不携带，兼容本地假服务端）。
func (u *Uploader) postJSON(path string, payload any) (*http.Response, error) {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(u.cfg.Endpoint, "/")+path,
		strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if u.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+u.cfg.Token)
	}
	return u.hc.Do(req)
}

// flushOnce 补传一批；成功标记 uploaded；失败保留待下轮（断网续传）。
func (u *Uploader) flushOnce() error {
	if u.revoked() {
		return fmt.Errorf("租户 %s 凭证已吊销，暂停上报", u.cfg.TenantID)
	}
	rows, err := u.store.Pending(u.cfg.BatchSize)
	if err != nil || len(rows) == 0 {
		return err
	}
	events := make([]Event, 0, len(rows))
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		events = append(events, r.event)
		ids = append(ids, r.id)
	}
	body, _ := json.Marshal(map[string]any{"tenant_id": u.cfg.TenantID, "events": events})
	_ = body
	resp, err := u.postJSON("/batch", map[string]any{"tenant_id": u.cfg.TenantID, "events": events})
	if err != nil {
		return fmt.Errorf("上报失败（数据保留本地待补传）: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("上报被云端拒绝: HTTP %d（数据保留本地）", resp.StatusCode)
	}
	return u.store.MarkUploaded(ids)
}

// heartbeatOnce 发送一次心跳。
func (u *Uploader) heartbeatOnce() {
	if u.revoked() {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"tenant_id": u.cfg.TenantID,
		"ts":        time.Now().UTC().Format(time.RFC3339),
	})
	resp, err := u.postJSON("/heartbeat", payload)
	if err == nil {
		_ = resp.Body.Close()
	}
	// 心跳失败不影响本地服务（PRD：断网时服务不中断）
}

// FlushNow 立即触发一次上报（测试与手动补传用）。
func (u *Uploader) FlushNow() error { return u.flushOnce() }

var _ = context.Background
