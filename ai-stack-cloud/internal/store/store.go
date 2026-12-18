// Package store 云端控制面存储（SQLite，与院端同为纯 Go 驱动）。
//
// 表：nodes（C01 设备台账）、port_alloc（C02 端口持久化）、usage（C04 计量）、
// models（C07 模型版本）、jobs（C09 训练/开发环境）、projects（C10 配额）。
package store

import (
	"database/sql"
	"strings"

	_ "modernc.org/sqlite"
)

// Store 云端存储。
type Store struct {
	DB *sql.DB
}

// Open 打开并迁移。
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭。
func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate() error {
	_, err := s.DB.Exec(`
CREATE TABLE IF NOT EXISTS nodes (
	id TEXT PRIMARY KEY,            -- 节点标识（agent 上报）
	hostname TEXT NOT NULL,
	address TEXT NOT NULL DEFAULT '', -- agent 上报的本机可达 IP（Deployment 端点/探测用）
	mode TEXT NOT NULL DEFAULT 'k8s', -- baremetal / k8s
	labels TEXT NOT NULL DEFAULT '{}', -- JSON，按标签调度
	gpus TEXT NOT NULL DEFAULT '[]',   -- JSON 卡列表（型号/显存/驱动/温度/功耗/利用率）
	status TEXT NOT NULL DEFAULT 'online', -- online / unavailable
	last_seen TEXT NOT NULL,
	agent_version TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS port_alloc (
	node_id TEXT NOT NULL, port INTEGER NOT NULL, owner TEXT NOT NULL, allocated_at TEXT NOT NULL,
	PRIMARY KEY (node_id, port)
);
CREATE TABLE IF NOT EXISTS usage (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	ts TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
	api_key_id TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL,
	cached_tokens INTEGER NOT NULL DEFAULT 0, requests INTEGER NOT NULL DEFAULT 1,
	error_code TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_usage_key ON usage(api_key_id);
CREATE INDEX IF NOT EXISTS idx_usage_project ON usage(project);
CREATE TABLE IF NOT EXISTS models (
	id TEXT PRIMARY KEY,             -- name@version
	name TEXT NOT NULL, version TEXT NOT NULL,
	source TEXT NOT NULL,            -- hf:/s3:/local:
	status TEXT NOT NULL,            -- importing / downloaded / failed
	vram_mb INTEGER NOT NULL DEFAULT 0, quant TEXT NOT NULL DEFAULT '', ctx_len INTEGER NOT NULL DEFAULT 0,
	engine TEXT NOT NULL DEFAULT 'vllm',
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY, kind TEXT NOT NULL,       -- dev / train
	project TEXT NOT NULL, name TEXT NOT NULL,
	yaml TEXT NOT NULL, status TEXT NOT NULL,      -- queued / running / done / failed / preempted
	node TEXT NOT NULL DEFAULT '', priority TEXT NOT NULL DEFAULT 'normal',
	gpus INTEGER NOT NULL DEFAULT 1, submitted_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS projects (
	name TEXT PRIMARY KEY, max_gpus INTEGER NOT NULL DEFAULT 0, max_jobs INTEGER NOT NULL DEFAULT 0
);`)
	if err != nil {
		return err
	}
	// 旧库补列（幂等）：nodes.address（2026-12-17：agent 上报可达 IP）
	if _, err := s.DB.Exec(`ALTER TABLE nodes ADD COLUMN address TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	// 旧库补列（幂等）：jobs.access_token（2026-12-18：F-T-03 训练环境默认 token 鉴权）
	if _, err := s.DB.Exec(`ALTER TABLE jobs ADD COLUMN access_token TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	return nil
}
