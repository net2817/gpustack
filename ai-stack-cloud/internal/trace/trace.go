// Package trace 实现请求级 LLM 追踪（PRD v2.0 N-5，对标 GPUStack request_traces）。
//
// 能力：
//   - 每个推理请求生成 trace_id（贯穿网关→上游，X-PIME-Trace-ID 头透传）
//   - TTFT：非流式=响应首字节到完成的时间分解；流式=首 chunk 到达时刻（prefill 完成的近似）
//   - prefill/decode 分解：prefill_ms ≈ TTFT（首 token 前耗时），decode_ms ≈ 完成-TTFT
//   - 网关侧自动记录：路由、模型、Key、项目、状态码、token 数（来自 usage）
//   - 落库 SQLite（与 metrics 同构，生产可切 ClickHouse），保留窗口可配
//   - 查询 API：按 trace_id 精查、按路由/模型/时间窗列表、P99 分解聚合
//
// 设计：TraceSink 接口（网关只管采样上报），存储实现与查询分离；
// 采样率默认 1.0（全量），生产可调低（0.01~0.1）。
package trace

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Span 单请求追踪记录。
type Span struct {
	TraceID   string  `json:"trace_id"`             // 贯穿网关→上游
	TS        string  `json:"ts"`                   // 开始时间 UTC
	Route     string  `json:"route"`                // 路由名（业务视角）
	Model     string  `json:"model"`                // 上游 served-model-name
	KeyID     string  `json:"key_id"`               // API Key 名
	Project   string  `json:"project"`              // 归属项目
	SessionID string  `json:"session_id,omitempty"` // F-I-04 会话标识（X-PIME-Session 头 / 请求体 user；空=无会话语义）
	Org       string  `json:"org,omitempty"`        // 归因组织（gateway_keys.org 快照；'' = 无组织归因）
	User      string  `json:"user,omitempty"`       // 归因用户（gateway_keys.user 快照；成本明细 user 维度）
	Turn      int64   `json:"turn,omitempty"`       // 会话内轮次（同 session 第 N 个请求，Store 落库时计数）
	Status    int     `json:"status"`               // HTTP 状态
	Stream    bool    `json:"stream"`               // 是否流式
	TTFTMs    float64 `json:"ttft_ms"`              // 首 token 延迟（流式=首 chunk 到达；非流式≈总延迟近似）
	PrefillMs float64 `json:"prefill_ms"`           // ≈ TTFTMs（首 token 前的阶段）
	DecodeMs  float64 `json:"decode_ms"`            // 完成 - TTFT（流式才有意义；非流式 0）
	TotalMs   float64 `json:"total_ms"`
	PromptTok int64   `json:"prompt_tokens"`
	CompTok   int64   `json:"completion_tokens"`
	CachedTok int64   `json:"cached_tokens"`
	Estimated bool    `json:"estimated"` // usage 缺失按字节估算
	ErrCode   string  `json:"err_code,omitempty"`
}

// Sink 追踪写入接口（网关调用）。
type Sink interface {
	// Record 采样通过时写入一条 span。
	Record(s Span)
	// Sampled 本请求是否采样（trace_id 已生成，头透传始终执行）。
	Sampled() bool
}

// NewTraceID 生成 16 字节 hex trace id。
func NewTraceID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Store SQLite 追踪存储。
type Store struct {
	db       *sql.DB
	mu       sync.Mutex
	sample   float64 // 采样率 [0,1]
	rngState uint32
	nowFn    func() time.Time
	buf      []Span // 写缓冲（满 32 条或 Flush 时落库）
}

// NewStore 打开并迁移（复用已有 DB 时表已存在则跳过）。
func NewStore(db *sql.DB, sampleRate float64) (*Store, error) {
	if sampleRate <= 0 {
		sampleRate = 1.0
	}
	if sampleRate > 1 {
		sampleRate = 1
	}
	s := &Store{db: db, sample: sampleRate, nowFn: time.Now}
	// 2s 定时落库（Record 注释承诺的语义；避免低流量下 span 长时间滞留缓冲）
	go func() {
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		for range tk.C {
			_ = s.Flush()
		}
	}()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS request_traces (
		trace_id TEXT NOT NULL,
		ts TEXT NOT NULL,
		route TEXT NOT NULL,
		model TEXT NOT NULL,
		key_id TEXT NOT NULL DEFAULT '',
		project TEXT NOT NULL DEFAULT '',
		status INTEGER NOT NULL,
		stream INTEGER NOT NULL DEFAULT 0,
		ttft_ms REAL NOT NULL DEFAULT 0,
		prefill_ms REAL NOT NULL DEFAULT 0,
		decode_ms REAL NOT NULL DEFAULT 0,
		total_ms REAL NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0,
		estimated INTEGER NOT NULL DEFAULT 0,
		err_code TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '',
		turn INTEGER NOT NULL DEFAULT 0,
		org TEXT NOT NULL DEFAULT '',
		user TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_traces_route_ts ON request_traces(route, ts);
	CREATE INDEX IF NOT EXISTS idx_traces_model_ts ON request_traces(model, ts);`); err != nil {
		return nil, err
	}
	// 旧库迁移（幂等）：F-I-04 会话层级两列 + 会话索引
	for _, ddl := range []string{
		`ALTER TABLE request_traces ADD COLUMN session_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE request_traces ADD COLUMN turn INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE request_traces ADD COLUMN org TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE request_traces ADD COLUMN user TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_traces_session_ts ON request_traces(session_id, ts)`,
	} {
		if _, err := db.Exec(ddl); err != nil && !strings.Contains(err.Error(), "duplicate column") &&
			!strings.Contains(err.Error(), "already exists") {
			return nil, err
		}
	}
	return s, nil
}

// Close 关闭。
func (s *Store) Close() error { return s.db.Close() }

// Sampled 采样判定（确定性伪随机，避免引入全局 rand 锁）。
func (s *Store) Sampled() bool {
	if s.sample >= 1 {
		return true
	}
	s.mu.Lock()
	s.rngState = s.rngState*1664525 + 1013904223
	v := float64(s.rngState>>8) / float64(1<<24)
	s.mu.Unlock()
	return v < s.sample
}

// Record 写入一条 span（异步批量缓冲，满 32 条或 2s 落库）。
func (s *Store) Record(sp Span) {
	s.mu.Lock()
	s.buf = append(s.buf, sp)
	flush := len(s.buf) >= 32
	s.mu.Unlock()
	if flush {
		s.Flush()
	}
}

var nowFn = time.Now

// Flush 落库缓冲。
func (s *Store) Flush() error {
	s.mu.Lock()
	if len(s.buf) == 0 {
		s.mu.Unlock()
		return nil
	}
	batch := s.buf
	s.buf = nil
	s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO request_traces
		(trace_id,ts,route,model,key_id,project,status,stream,ttft_ms,prefill_ms,decode_ms,total_ms,
		 prompt_tokens,completion_tokens,cached_tokens,estimated,err_code,session_id,turn,org,user)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	flushTurn := map[string]int64{} // F-I-04：同批同 session 的轮次互见
	for _, sp := range batch {
		streamInt := 0
		if sp.Stream {
			streamInt = 1
		}
		estInt := 0
		if sp.Estimated {
			estInt = 1
		}
		turn := sp.Turn
		if sp.SessionID != "" && turn == 0 {
			// 轮次计数：同 session 已有 span 数 +1（批内互见：flushCounters 缓存本批已计值）
			_ = s.db.QueryRow(`SELECT COUNT(*) FROM request_traces WHERE session_id=?`, sp.SessionID).Scan(&turn)
			if cached, ok := flushTurn[sp.SessionID]; ok && cached >= turn {
				turn = cached
			}
			turn++
			flushTurn[sp.SessionID] = turn
		}
		if _, err := stmt.Exec(sp.TraceID, sp.TS, sp.Route, sp.Model, sp.KeyID, sp.Project,
			sp.Status, streamInt, sp.TTFTMs, sp.PrefillMs, sp.DecodeMs, sp.TotalMs,
			sp.PromptTok, sp.CompTok, sp.CachedTok, estInt, sp.ErrCode, sp.SessionID, turn, sp.Org, sp.User); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := stmt.Close(); err != nil {
		return err
	}
	return tx.Commit()
}

// Get 按 trace_id 精查。
func (s *Store) Get(traceID string) (*Span, error) {
	row := s.db.QueryRow(`SELECT trace_id,ts,route,model,key_id,project,status,stream,
		ttft_ms,prefill_ms,decode_ms,total_ms,prompt_tokens,completion_tokens,cached_tokens,estimated,err_code
		FROM request_traces WHERE trace_id=?`, traceID)
	return scanSpan(row.Scan)
}

// List 按路由/模型/时间窗倒序列表（limit 上限 500）。
func (s *Store) List(route, model string, from time.Time, limit int) ([]Span, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	where := []string{"ts>=?"}
	args := []any{from.UTC().Format(time.RFC3339)}
	if route != "" {
		where = append(where, "route=?")
		args = append(args, route)
	}
	if model != "" {
		where = append(where, "model=?")
		args = append(args, model)
	}
	rows, err := s.db.Query(`SELECT trace_id,ts,route,model,key_id,project,status,stream,
		ttft_ms,prefill_ms,decode_ms,total_ms,prompt_tokens,completion_tokens,cached_tokens,estimated,err_code
		FROM request_traces WHERE `+strings.Join(where, " AND ")+` ORDER BY ts DESC LIMIT ?`,
		append(args, limit)...)
	if err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Span
	for rows.Next() {
		sp, err := scanSpan(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *sp)
	}
	return out, rows.Err()
}

// TTFTSummary 路由级 TTFT 分解聚合（P50/P95/P99 + prefill/decode 占比）。
type TTFTSummary struct {
	Route        string  `json:"route"`
	Samples      int64   `json:"samples"`
	TTFTP50Ms    float64 `json:"ttft_p50_ms"`
	TTFTP95Ms    float64 `json:"ttft_p95_ms"`
	TTFTP99Ms    float64 `json:"ttft_p99_ms"`
	PrefillP50Ms float64 `json:"prefill_p50_ms"`
	DecodeP50Ms  float64 `json:"decode_p50_ms"`
	PrefillShare float64 `json:"prefill_share"` // prefill/(prefill+decode) 均值
	StreamRatio  float64 `json:"stream_ratio"`
}

// Summary 聚合窗口内某路由（空=全部）的 TTFT 分解。
func (s *Store) Summary(route string, from time.Time) (*TTFTSummary, error) {
	where := "ts>=?"
	args := []any{from.UTC().Format(time.RFC3339)}
	if route != "" {
		where += " AND route=?"
		args = append(args, route)
	}
	rows, err := s.db.Query(`SELECT ttft_ms, prefill_ms, decode_ms, stream FROM request_traces WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ttfts, prefillMs, decodeMs []float64
	var streamN, totalN int
	for rows.Next() {
		var t, pf, dc float64
		var st int
		if err := rows.Scan(&t, &pf, &dc, &st); err != nil {
			return nil, err
		}
		ttfts = append(ttfts, t)
		prefillMs = append(prefillMs, pf)
		decodeMs = append(decodeMs, dc)
		totalN++
		if st == 1 {
			streamN++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ttfts) == 0 {
		return &TTFTSummary{Route: route}, nil
	}
	sortF := func(xs []float64) []float64 {
		out := append([]float64(nil), xs...)
		for i := 1; i < len(out); i++ {
			for j := i; j > 0 && out[j] < out[j-1]; j-- {
				out[j], out[j-1] = out[j-1], out[j]
			}
		}
		return out
	}
	pct := func(xs []float64, q float64) float64 {
		if len(xs) == 0 {
			return 0
		}
		s := sortF(xs)
		return s[min(len(s)-1, int(float64(len(s))*q))]
	}
	var pfSum, dcSum float64
	for i := range prefillMs {
		pfSum += prefillMs[i]
		dcSum += decodeMs[i]
	}
	share := 0.0
	if pfSum+dcSum > 0 {
		share = pfSum / (pfSum + dcSum)
	}
	return &TTFTSummary{
		Route: route, Samples: int64(totalN),
		TTFTP50Ms: pct(ttfts, .50), TTFTP95Ms: pct(ttfts, .95), TTFTP99Ms: pct(ttfts, .99),
		PrefillP50Ms: pct(prefillMs, .50), DecodeP50Ms: pct(decodeMs, .50),
		PrefillShare: share, StreamRatio: float64(streamN) / float64(totalN),
	}, nil
}

// Retention 清理窗口外数据（后台周期调用）。
func (s *Store) Retention(keep time.Duration) (int64, error) {
	cut := s.nowFn().Add(-keep).UTC().Format(time.RFC3339)
	res, err := s.db.Exec(`DELETE FROM request_traces WHERE ts<?`, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanSpan(scan func(dest ...any) error) (*Span, error) {
	var sp Span
	var streamInt, estInt int
	if err := scan(&sp.TraceID, &sp.TS, &sp.Route, &sp.Model, &sp.KeyID, &sp.Project,
		&sp.Status, &streamInt, &sp.TTFTMs, &sp.PrefillMs, &sp.DecodeMs, &sp.TotalMs,
		&sp.PromptTok, &sp.CompTok, &sp.CachedTok, &estInt, &sp.ErrCode); err != nil {
		return nil, err
	}
	sp.Stream = streamInt == 1
	sp.Estimated = estInt == 1
	return &sp, nil
}

// scanSpanWithSession 会话层级查询用（多两列）。
func scanSpanWithSession(scan func(dest ...any) error) (*Span, error) {
	var sp Span
	var streamInt, estInt int
	if err := scan(&sp.TraceID, &sp.TS, &sp.Route, &sp.Model, &sp.KeyID, &sp.Project,
		&sp.Status, &streamInt, &sp.TTFTMs, &sp.PrefillMs, &sp.DecodeMs, &sp.TotalMs,
		&sp.PromptTok, &sp.CompTok, &sp.CachedTok, &estInt, &sp.ErrCode, &sp.SessionID, &sp.Turn); err != nil {
		return nil, err
	}
	sp.Stream = streamInt == 1
	sp.Estimated = estInt == 1
	return &sp, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// MarshalJSON 供控制台 API 直接输出。
func (sp Span) MarshalJSON() ([]byte, error) {
	type alias Span
	return json.Marshal(alias(sp))
}

var _ Sink = (*Store)(nil)
var _ = fmt.Sprintf

// SessionSummary 会话聚合视图（F-OB-05）：一屏可见全部轮次与成本面。
type SessionSummary struct {
	SessionID  string  `json:"session_id"`
	Turns      int64   `json:"turns"` // 轮次数（span 数）
	FirstTS    string  `json:"first_ts"`
	LastTS     string  `json:"last_ts"`
	PromptTok  int64   `json:"prompt_tokens"`
	CompTok    int64   `json:"completion_tokens"`
	CachedTok  int64   `json:"cached_tokens"`
	Errors     int64   `json:"errors"`
	AvgTotalMs float64 `json:"avg_total_ms"`
	MaxTotalMs float64 `json:"max_total_ms"`
	Models     string  `json:"models"` // 涉及的 model（逗号分隔，去重）
}

// ListSessions 会话列表（按最近活跃排序；session_id 非空的 span 聚合）。
func (s *Store) ListSessions(limit int) ([]SessionSummary, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT session_id, COUNT(*), MIN(ts), MAX(ts),
		SUM(prompt_tokens), SUM(completion_tokens), SUM(cached_tokens),
		SUM(CASE WHEN err_code!='' THEN 1 ELSE 0 END),
		AVG(total_ms), MAX(total_ms),
		GROUP_CONCAT(DISTINCT model)
		FROM request_traces WHERE session_id != '' GROUP BY session_id
		ORDER BY MAX(ts) DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionSummary
	for rows.Next() {
		var v SessionSummary
		if err := rows.Scan(&v.SessionID, &v.Turns, &v.FirstTS, &v.LastTS,
			&v.PromptTok, &v.CompTok, &v.CachedTok, &v.Errors,
			&v.AvgTotalMs, &v.MaxTotalMs, &v.Models); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SessionTurns 单会话全部轮次（turn 升序；F-OB-05 会话详情页数据源）。
func (s *Store) SessionTurns(sessionID string, limit int) ([]Span, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT trace_id,ts,route,model,key_id,project,status,stream,
		ttft_ms,prefill_ms,decode_ms,total_ms,prompt_tokens,completion_tokens,cached_tokens,estimated,err_code,session_id,turn
		FROM request_traces WHERE session_id=? ORDER BY turn ASC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Span
	for rows.Next() {
		sp, err := scanSpanWithSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *sp)
	}
	return out, rows.Err()
}
