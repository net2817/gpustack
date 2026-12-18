// Package orgusage 实现企业级用量聚合与组织维度归因（参考 GPUStack 官方 model_usages/
// usage 查询语义，吸收到 PRIME 计费与组织结构）。
//
// 官方语义对照（gpustack/gpustack schemas/model_usage.py、usage.py）：
//   - model_usages：日聚合表，量（token/请求数）不含价格；FK-less + *_name 快照列——
//     用量是归因/审计记录，必须比它引用的任何实体活得久，读路径对已删实体标注 "(Deleted)"
//   - usage 查询：group_by = date|user|api_key|route|organization；scope = self|all
//   - organization 维度 = API key 的归属 Org（consumer principal），跨组织调用时与
//     资源 owner 区分
//
// PRIME 落地：
//   - model_usage_daily：UTC 日桶聚合（date × org × user × api_key × route × model），
//     列为快照（org_name/user_name/key_name/route/model 直存文本，实体删除不失归因）
//   - 聚合源 = request_traces（逐请求明细，网关 recorder 落库）——聚合是派生视图，
//     可随时重建（幂等 Rebuild）
//   - Org/Group：org_members（user↔org 多对多 + owner/manager/member）、
//     groups/group_members（用户组，组内成员可被整体授予权限）
//   - 归因链：gateway_keys.org → request_traces.org → model_usage_daily.org_name
package orgusage

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Store 用量聚合存储（复用主库）。
type Store struct {
	DB *sql.DB
}

// NewStore 建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	s := &Store{DB: db}
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS model_usage_daily (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	date TEXT NOT NULL,
	org_name TEXT NOT NULL DEFAULT '',
	user_name TEXT NOT NULL DEFAULT '',
	key_name TEXT NOT NULL DEFAULT '',
	route TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	cached_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	request_count INTEGER NOT NULL DEFAULT 0,
	error_count INTEGER NOT NULL DEFAULT 0,
	estimated_cost_usd REAL NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL,
	UNIQUE(date, org_name, user_name, key_name, route, model)
);
CREATE INDEX IF NOT EXISTS idx_mud_date ON model_usage_daily(date);
CREATE INDEX IF NOT EXISTS idx_mud_org_date ON model_usage_daily(org_name, date);
`)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS org_members (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	org TEXT NOT NULL,
	username TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'member',
	created_at TEXT NOT NULL,
	UNIQUE(org, username)
);
CREATE TABLE IF NOT EXISTS groups (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL UNIQUE,
	org TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS group_members (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	group_name TEXT NOT NULL,
	username TEXT NOT NULL,
	created_at TEXT NOT NULL,
	UNIQUE(group_name, username)
);
`)
	return s, err
}

// DailyRow 日聚合行（group_by 查询返回）。
type DailyRow struct {
	Date             string  `json:"date,omitempty"`
	Org              string  `json:"org,omitempty"`
	User             string  `json:"user,omitempty"`
	Key              string  `json:"api_key,omitempty"`
	Route            string  `json:"route,omitempty"`
	Model            string  `json:"model,omitempty"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	EstimatedUSD     float64 `json:"estimated_cost_usd"`
}

// QueryParams usage 查询（官方语义）。
type QueryParams struct {
	From    string // YYYY-MM-DD（含）；空 = 不限
	To      string // YYYY-MM-DD（含）
	Org     string // 组织过滤
	User    string
	Key     string
	GroupBy string // date | user | api_key | route | model | organization
	Scope   string // self（限 user）/ all（限 org 或平台）
	Limit   int
}

// Query 按 group_by 维度聚合查询。返回排序稳定的行（按量降序、维度名升序）。
func (s *Store) Query(p QueryParams) ([]*DailyRow, error) {
	var dim string
	switch strings.ToLower(p.GroupBy) {
	case "", "date":
		dim = "date"
	case "user":
		dim = "user_name"
	case "api_key", "key":
		dim = "key_name"
	case "route":
		dim = "route"
	case "model":
		dim = "model"
	case "organization", "org":
		dim = "org_name"
	default:
		return nil, fmt.Errorf("group_by 须为 date/user/api_key/route/model/organization")
	}
	dims := []string{dim}
	if dim != "date" {
		dims = []string{"date", dim} // 官方语义：非日期维度时保留日期列
	}

	where := []string{"1=1"}
	args := []any{}
	if p.From != "" {
		where = append(where, "date >= ?")
		args = append(args, p.From)
	}
	if p.To != "" {
		where = append(where, "date <= ?")
		args = append(args, p.To)
	}
	if p.Org != "" {
		where = append(where, "org_name = ?")
		args = append(args, p.Org)
	}
	if p.User != "" {
		where = append(where, "user_name = ?")
		args = append(args, p.User)
	}
	if p.Key != "" {
		where = append(where, "key_name = ?")
		args = append(args, p.Key)
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 200
	}

	q := fmt.Sprintf(`SELECT %s,
			SUM(prompt_tokens), SUM(cached_tokens), SUM(completion_tokens),
			SUM(request_count), SUM(error_count), SUM(estimated_cost_usd)
		FROM model_usage_daily
		WHERE %s
		GROUP BY %s
		ORDER BY SUM(request_count) DESC, %s ASC
		LIMIT %d`,
		strings.Join(dims, ","), strings.Join(where, " AND "),
		strings.Join(dims, ","), dims[len(dims)-1], limit)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*DailyRow{}
	for rows.Next() {
		r := &DailyRow{}
		dest := make([]any, 0, len(dims)+6)
		for range dims {
			dest = append(dest, new(string))
		}
		dest = append(dest, &r.PromptTokens, &r.CachedTokens, &r.CompletionTokens,
			&r.Requests, &r.Errors, &r.EstimatedUSD)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for i, dp := range dest[:len(dims)] {
			v := *dp.(*string)
			switch dims[i] {
			case "date":
				r.Date = v
			case "user_name":
				r.User = v
			case "key_name":
				r.Key = v
			case "route":
				r.Route = v
			case "model":
				r.Model = v
			case "org_name":
				r.Org = v
			}
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Requests >= out[j].Requests })
	return out, rows.Err()
}

// Rebuild 从 request_traces 全量重建日聚合（幂等；聚合是派生视图可随时重建）。
// 归因：request_traces.org 列（gateway_keys.org 快照；旧库无该列 = 空组织）。
func (s *Store) Rebuild() (int64, error) {
	if _, err := s.DB.Exec(`DELETE FROM model_usage_daily`); err != nil {
		return 0, err
	}
	res, err := s.DB.Exec(`
INSERT INTO model_usage_daily (date, org_name, user_name, key_name, route, model,
	prompt_tokens, cached_tokens, completion_tokens, request_count, error_count,
	estimated_cost_usd, updated_at)
SELECT substr(ts, 1, 10),
	COALESCE(org, ''),
	key_id,
	key_id,
	route,
	model,
	SUM(CASE WHEN status < 400 THEN prompt_tokens ELSE 0 END),
	SUM(CASE WHEN status < 400 THEN cached_tokens ELSE 0 END),
	SUM(CASE WHEN status < 400 THEN completion_tokens ELSE 0 END),
	COUNT(*),
	SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),
	SUM(CASE WHEN status < 400 THEN estimated ELSE 0 END),
	?
	FROM request_traces
	GROUP BY substr(ts, 1, 10), COALESCE(org, ''), key_id, route, model`, nowUTC())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecordAggregate 从单请求明细增量累计一条聚合（UNIQUE 冲突累加）。
// 与 Rebuild 二选一：高频路径用增量，管理面用 Rebuild。
func (s *Store) RecordAggregate(org, keyName, route, model string, ts string,
	prompt, cached, completion int64, isErr bool, estimated float64) error {
	if len(ts) < 10 {
		ts = nowUTC()
	}
	date := ts[:10]
	_, err := s.DB.Exec(`
INSERT INTO model_usage_daily (date, org_name, user_name, key_name, route, model,
	prompt_tokens, cached_tokens, completion_tokens, request_count, error_count,
	estimated_cost_usd, updated_at)
	VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(date, org_name, user_name, key_name, route, model) DO UPDATE SET
		prompt_tokens = prompt_tokens + excluded.prompt_tokens,
		cached_tokens = cached_tokens + excluded.cached_tokens,
		completion_tokens = completion_tokens + excluded.completion_tokens,
		request_count = request_count + excluded.request_count,
		error_count = error_count + excluded.error_count,
		estimated_cost_usd = estimated_cost_usd + excluded.estimated_cost_usd,
		updated_at = excluded.updated_at`,
		date, org, "", keyName, route, model, prompt, cached, completion,
		1, boolInt(isErr), estimated, nowUTC())
	return err
}

// ---- 组织成员管理（官方 Principal/memberships 语义的 PRIME 简化：org_members 表） ----

// OrgMember 组织成员。
type OrgMember struct {
	Org      string `json:"org"`
	Username string `json:"username"`
	Role     string `json:"role"` // owner / manager / member
}

// AddOrgMember 加成员（org 存在性由调用方保证；重复加入报错）。
func (s *Store) AddOrgMember(org, username, role string) error {
	switch strings.ToLower(role) {
	case "owner", "manager", "member", "":
		role = strings.ToLower(role)
		if role == "" {
			role = "member"
		}
	default:
		return fmt.Errorf("role 须为 owner/manager/member")
	}
	_, err := s.DB.Exec(`INSERT INTO org_members (org, username, role, created_at)
		VALUES (?,?,?,?)`, org, username, role, nowUTC())
	return err
}

// RemoveOrgMember 移除成员（最后一名 owner 不可移除——组织必须留 owner）。
func (s *Store) RemoveOrgMember(org, username string) error {
	var owners int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM org_members WHERE org=? AND role='owner'`, org).Scan(&owners); err != nil {
		return err
	}
	var role string
	if err := s.DB.QueryRow(`SELECT role FROM org_members WHERE org=? AND username=?`, org, username).Scan(&role); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("成员 %s 不在组织 %s", username, org)
		}
		return err
	}
	if role == "owner" && owners <= 1 {
		return fmt.Errorf("组织 %s 仅剩一名 owner，不可移除", org)
	}
	_, err := s.DB.Exec(`DELETE FROM org_members WHERE org=? AND username=?`, org, username)
	return err
}

// SetOrgRole 调整成员角色。
func (s *Store) SetOrgRole(org, username, role string) error {
	if _, err := s.DB.Exec(`UPDATE org_members SET role=? WHERE org=? AND username=?`, strings.ToLower(role), org, username); err != nil {
		return err
	}
	return nil
}

// ListOrgMembers 组织成员列表。
func (s *Store) ListOrgMembers(org string) ([]*OrgMember, error) {
	rows, err := s.DB.Query(`SELECT org, username, role FROM org_members WHERE org=? ORDER BY role, username`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*OrgMember{}
	for rows.Next() {
		m := &OrgMember{}
		if err := rows.Scan(&m.Org, &m.Username, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// OrgsOfUser 用户所属组织列表。
func (s *Store) OrgsOfUser(username string) ([]string, error) {
	rows, err := s.DB.Query(`SELECT org FROM org_members WHERE username=? ORDER BY org`, username)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ---- 用户组（官方 UserGroup 语义：组是平级主体、成员经由 membership） ----

// Group 用户组。
type Group struct {
	Name        string `json:"name"`
	Org         string `json:"org,omitempty"`
	Description string `json:"description,omitempty"`
	Members     int    `json:"members"`
}

// AddGroup 建组。
func (s *Store) AddGroup(name, org, description string) error {
	_, err := s.DB.Exec(`INSERT INTO groups (name, org, description, created_at) VALUES (?,?,?,?)`,
		name, org, description, nowUTC())
	return err
}

// DeleteGroup 删组（连带成员关系）。
func (s *Store) DeleteGroup(name string) error {
	if _, err := s.DB.Exec(`DELETE FROM group_members WHERE group_name=?`, name); err != nil {
		return err
	}
	_, err := s.DB.Exec(`DELETE FROM groups WHERE name=?`, name)
	return err
}

// AddGroupMember / RemoveGroupMember 组成员管理。
func (s *Store) AddGroupMember(group, username string) error {
	_, err := s.DB.Exec(`INSERT INTO group_members (group_name, username, created_at) VALUES (?,?,?)`,
		group, username, nowUTC())
	return err
}

// RemoveGroupMember 移除组成员。
func (s *Store) RemoveGroupMember(group, username string) error {
	_, err := s.DB.Exec(`DELETE FROM group_members WHERE group_name=? AND username=?`, group, username)
	return err
}

// ListGroups 组列表（含成员数——官方 denormalized members 口径，免 N+1）。
func (s *Store) ListGroups(org string) ([]*Group, error) {
	q := `SELECT g.name, g.org, g.description, (SELECT COUNT(*) FROM group_members m WHERE m.group_name=g.name)
		FROM groups g`
	args := []any{}
	if org != "" {
		q += ` WHERE g.org=?`
		args = append(args, org)
	}
	q += ` ORDER BY g.name`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Group{}
	for rows.Next() {
		g := &Group{}
		if err := rows.Scan(&g.Name, &g.Org, &g.Description, &g.Members); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
