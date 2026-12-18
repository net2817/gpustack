package trace

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// session_test.go：F-I-04 会话层级 + F-OB-05 会话视图验收。

func newTraceStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "tr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// 同 session 三次 Record → turn 1/2/3 递增；无 session 的 span turn=0。
func TestSessionTurnNumbering(t *testing.T) {
	s := newTraceStore(t)
	for i := 0; i < 3; i++ {
		s.Record(Span{TraceID: "0af7651916cd43dd8448eb211c8021" + string(rune('a'+i)), TS: "2026-12-19T01:0" + string(rune('0'+i)) + ":00Z",
			Route: "r1", Model: "m1", Status: 200, SessionID: "sess-abc"})
	}
	s.Record(Span{TraceID: "bff7651916cd43dd8448eb211c802199", TS: "2026-12-19T01:05:00Z",
		Route: "r1", Model: "m1", Status: 200})
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	turns, err := s.SessionTurns("sess-abc", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 3 {
		t.Fatalf("应 3 轮: %d", len(turns))
	}
	for i, sp := range turns {
		if sp.Turn != int64(i+1) {
			t.Fatalf("turn#%d 应 %d: %d", i, i+1, sp.Turn)
		}
		if sp.SessionID != "sess-abc" {
			t.Fatalf("session_id 应回读: %s", sp.SessionID)
		}
	}
}

// ListSessions 聚合：轮次数、token 合计、错误数、model 去重。
func TestListSessionsAggregation(t *testing.T) {
	s := newTraceStore(t)
	s.Record(Span{TraceID: "0af7651916cd43dd8448eb211c8021aa", TS: "2026-12-19T01:00:00Z",
		Route: "r1", Model: "m1", Status: 200, SessionID: "sess-1", PromptTok: 100, CompTok: 50})
	s.Record(Span{TraceID: "0af7651916cd43dd8448eb211c8021bb", TS: "2026-12-19T01:01:00Z",
		Route: "r1", Model: "m2", Status: 500, SessionID: "sess-1", PromptTok: 80, CompTok: 30, ErrCode: "HTTP500"})
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	sessions, err := s.ListSessions(50)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("应 1 会话: %d", len(sessions))
	}
	v := sessions[0]
	if v.Turns != 2 || v.PromptTok != 180 || v.CompTok != 80 || v.Errors != 1 {
		t.Fatalf("聚合错: %+v", v)
	}
	if v.Models != "m1,m2" {
		t.Fatalf("models 去重拼接错: %q", v.Models)
	}
}

// 旧库迁移：无 session 列的存量表打开后自动补列（幂等不报错）。
func TestSessionColumnsMigration(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// 造旧 schema（无 session 列）
	if _, err := db.Exec(`CREATE TABLE request_traces (
		trace_id TEXT NOT NULL, ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
		key_id TEXT NOT NULL DEFAULT '', project TEXT NOT NULL DEFAULT '', status INTEGER NOT NULL,
		stream INTEGER NOT NULL DEFAULT 0, ttft_ms REAL NOT NULL DEFAULT 0, prefill_ms REAL NOT NULL DEFAULT 0,
		decode_ms REAL NOT NULL DEFAULT 0, total_ms REAL NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0, completion_tokens INTEGER NOT NULL DEFAULT 0,
		cached_tokens INTEGER NOT NULL DEFAULT 0, estimated INTEGER NOT NULL DEFAULT 0,
		err_code TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(db, 1.0); err != nil {
		t.Fatalf("旧库迁移应成功: %v", err)
	}
	var cols int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('request_traces') WHERE name IN ('session_id','turn')`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if cols != 2 {
		t.Fatalf("迁移后应有 session_id+turn 两列: %d", cols)
	}
}
