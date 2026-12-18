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
	// project 维度列（用量分摊到项目；幂等迁移——旧行为兼容：增量路径对旧 UNIQUE 冲突退化合并）
	var colProj string
	_ = db.QueryRow(`SELECT name FROM pragma_table_info('model_usage_daily') WHERE name='project'`).Scan(&colProj)
	if colProj == "" {
		for _, ddl := range []string{
			`ALTER TABLE model_usage_daily ADD COLUMN project TEXT NOT NULL DEFAULT ''`,
			`CREATE INDEX IF NOT EXISTS idx_mud_project_date ON model_usage_daily(project, date)`,
		} {
			if _, err := db.Exec(ddl); err != nil &&
				!strings.Contains(err.Error(), "duplicate") && !strings.Contains(err.Error(), "exists") {
				return nil, err
			}
		}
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
	Project          string  `json:"project,omitempty"`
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
	Project string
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
	case "project":
		dim = "project"
	case "organization", "org":
		dim = "org_name"
	default:
		return nil, fmt.Errorf("group_by 须为 date/user/api_key/route/model/project/organization")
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
	if p.Project != "" {
		where = append(where, "project = ?")
		args = append(args, p.Project)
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
			case "project":
				r.Project = v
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
INSERT INTO model_usage_daily (date, org_name, user_name, key_name, route, model, project,
	prompt_tokens, cached_tokens, completion_tokens, request_count, error_count,
	estimated_cost_usd, updated_at)
SELECT substr(ts, 1, 10),
	COALESCE(org, ''),
	COALESCE(NULLIF(user, ''), key_id),
	key_id,
	route,
	model,
	COALESCE(project, ''),
	SUM(CASE WHEN status < 400 THEN prompt_tokens ELSE 0 END),
	SUM(CASE WHEN status < 400 THEN cached_tokens ELSE 0 END),
	SUM(CASE WHEN status < 400 THEN completion_tokens ELSE 0 END),
	COUNT(*),
	SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),
	SUM(CASE WHEN status < 400 THEN estimated ELSE 0 END),
	?
	FROM request_traces
	GROUP BY substr(ts, 1, 10), COALESCE(org, ''), COALESCE(NULLIF(user, ''), key_id), key_id, route, model, COALESCE(project, '')`, nowUTC())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecordAggregate 从单请求明细增量累计一条聚合（UNIQUE 冲突累加）。
// 与 Rebuild 二选一：高频路径用增量，管理面用 Rebuild。
func (s *Store) RecordAggregate(org, user, project, keyName, route, model string, ts string,
	prompt, cached, completion int64, isErr bool, estimated float64) error {
	if len(ts) < 10 {
		ts = nowUTC()
	}
	date := ts[:10]
	if user == "" {
		user = keyName // 无用户归因退化为 Key 名（成本明细 user 维度不过空）
	}
	_, err := s.DB.Exec(`
INSERT INTO model_usage_daily (date, org_name, user_name, key_name, route, model, project,
	prompt_tokens, cached_tokens, completion_tokens, request_count, error_count,
	estimated_cost_usd, updated_at)
	VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(date, org_name, user_name, key_name, route, model) DO UPDATE SET
		prompt_tokens = prompt_tokens + excluded.prompt_tokens,
		cached_tokens = cached_tokens + excluded.cached_tokens,
		completion_tokens = completion_tokens + excluded.completion_tokens,
		request_count = request_count + excluded.request_count,
		error_count = error_count + excluded.error_count,
		estimated_cost_usd = estimated_cost_usd + excluded.estimated_cost_usd,
		updated_at = excluded.updated_at`,
		date, org, user, keyName, route, model, project, prompt, cached, completion,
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

// ---- 组织计费：月度预算与账单（内部额度管理=计费；参考官方 metered_usage 的
// 「量在计量表、价在汇总层」分层——PRIME 的价在 billing.ModelPrice×Charge，
// 这里做组织维度的费用汇总/预算闸门/账单出账） ----

// OrgBudget 组织月度预算（orgs 表扩列 budget_usd；0=不限；硬闸门=触顶后请求前拒绝）。
type OrgBudget struct {
	Org       string  `json:"org"`
	BudgetUSD float64 `json:"budget_usd"`
	MonthUsed float64 `json:"month_used_usd"`
	Month     string  `json:"month"` // YYYY-MM
	Fired     bool    `json:"fired"`
}

// orgBudgetMonth 当前账期（UTC 月）。
func orgBudgetMonth() string { return time.Now().UTC().Format("2006-01") }

// monthRange 月起止日期（聚合表 date 前缀口径）。
func monthRange(month string) (string, string) {
	start := month + "-01"
	// 下月 1 号减一天 = 本月末日；直接用月末 31 前缀匹配即可（date<=month-31 不存在多算风险：
	// 聚合表 date 均 YYYY-MM-DD，前缀月匹配即可）
	end := month + "-31"
	return start, end
}

// SetOrgBudget 设组织月度预算（0=不限）。
func (s *Store) SetOrgBudget(org string, usd float64) error {
	if usd < 0 {
		return fmt.Errorf("budget_usd 须 ≥0")
	}
	if _, err := s.DB.Exec(`ALTER TABLE orgs ADD COLUMN budget_usd REAL NOT NULL DEFAULT 0`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") && !strings.Contains(err.Error(), "already exists") {
		return err
	}
	// 组织不存在时入册（预算设置即建 org 行——成员/归因先行而 orgs 行缺失的合法场景）
	if _, err := s.DB.Exec(`INSERT OR IGNORE INTO orgs (name, created_at) VALUES (?, ?)`,
		org, nowUTC()); err != nil {
		return err
	}
	_, err := s.DB.Exec(`UPDATE orgs SET budget_usd=? WHERE name=?`, usd, org)
	return err
}

// OrgMonthUsed 组织当月（或指定月）累计费用（聚合表汇总，与 Charge 同口径的估算值）。
func (s *Store) OrgMonthUsed(org, month string) (float64, error) {
	if month == "" {
		month = orgBudgetMonth()
	}
	start, end := monthRange(month)
	var used float64
	err := s.DB.QueryRow(`SELECT COALESCE(SUM(estimated_cost_usd),0) FROM model_usage_daily
		WHERE org_name=? AND date>=? AND date<=?`, org, start, end).Scan(&used)
	return used, err
}

// CheckOrgBudgets 全组织预算检查：触顶标记 fired（org_budget_fired 同账期去重），
// 返回触顶组织列表（notify 外推；网关请求前闸门用 IsOrgExceeded）。
func (s *Store) CheckOrgBudgets() ([]*OrgBudget, error) {
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS org_budget_fired (
		org TEXT PRIMARY KEY,
		month TEXT NOT NULL
	)`); err != nil {
		return nil, err
	}
	month := orgBudgetMonth()
	rows, err := s.DB.Query(`SELECT name, COALESCE(budget_usd,0) FROM orgs WHERE COALESCE(budget_usd,0) > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fired := []*OrgBudget{}
	type pair struct {
		name   string
		budget float64
	}
	var list []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.name, &p.budget); err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	for _, p := range list {
		used, err := s.OrgMonthUsed(p.name, month)
		if err != nil {
			return nil, err
		}
		ob := &OrgBudget{Org: p.name, BudgetUSD: p.budget, MonthUsed: used, Month: month, Fired: used >= p.budget}
		if ob.Fired {
			var already string
			_ = s.DB.QueryRow(`SELECT month FROM org_budget_fired WHERE org=?`, p.name).Scan(&already)
			if already != month {
				if _, err := s.DB.Exec(`INSERT INTO org_budget_fired (org, month) VALUES (?,?)
					ON CONFLICT(org) DO UPDATE SET month=excluded.month`, p.name, month); err != nil {
					return nil, err
				}
			}
			fired = append(fired, ob)
		}
	}
	return fired, nil
}

// IsOrgExceeded 组织当月费用是否已超预算（网关请求前硬闸门；org 无预算/不存在 → false）。
func (s *Store) IsOrgExceeded(org string) (bool, error) {
	if org == "" {
		return false, nil
	}
	var budget float64
	err := s.DB.QueryRow(`SELECT COALESCE(budget_usd,0) FROM orgs WHERE name=?`, org).Scan(&budget)
	if err == sql.ErrNoRows || budget <= 0 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	used, err := s.OrgMonthUsed(org, "")
	if err != nil {
		return false, err
	}
	return used >= budget, nil
}

// OrgInvoice 组织月度费用汇总：按 route×model 细分的费用与用量行 + 合计。
// 口径（用户决策 2026-12-19）：内部额度管理不做发票/正式出账——这是给管理员看的
// 内部费用对账视图；快照列保证组织/Key 删除后历史汇总仍完整（官方 model_usages 审计语义）。
type OrgInvoice struct {
	Org   string      `json:"org"`
	Month string      `json:"month"`
	Lines []*DailyRow `json:"lines"`
	Total float64     `json:"total_usd"`
}

// InvoiceCSV 组织月度费用汇总 CSV 导出（内部对账视图导出；非发票）。
// 列：month,org,route,model,prompt_tokens,cached_tokens,completion_tokens,requests,errors,estimated_cost_usd
func (s *Store) InvoiceCSV(org, month string) (string, error) {
	inv, err := s.OrgInvoiceLines(org, month)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("month,org,route,model,prompt_tokens,cached_tokens,completion_tokens,requests,errors,estimated_cost_usd\n")
	for _, l := range inv.Lines {
		b.WriteString(fmt.Sprintf("%s,%s,%s,%s,%d,%d,%d,%d,%d,%.6f\n",
			inv.Month, inv.Org, l.Route, l.Model, l.PromptTokens, l.CachedTokens,
			l.CompletionTokens, l.Requests, l.Errors, l.EstimatedUSD))
	}
	b.WriteString(fmt.Sprintf("%s,%s,TOTAL,,,,,,,%.6f\n", inv.Month, inv.Org, inv.Total))
	return b.String(), nil
}

// OrgInvoiceLines 组织某月账单明细（route/model 维度）。
func (s *Store) OrgInvoiceLines(org, month string) (*OrgInvoice, error) {
	if month == "" {
		month = orgBudgetMonth()
	}
	start, end := monthRange(month)
	rows, err := s.DB.Query(`SELECT route, model,
			SUM(prompt_tokens), SUM(cached_tokens), SUM(completion_tokens),
			SUM(request_count), SUM(error_count), SUM(estimated_cost_usd)
		FROM model_usage_daily
		WHERE org_name=? AND date>=? AND date<=?
		GROUP BY route, model
		ORDER BY SUM(estimated_cost_usd) DESC`, org, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inv := &OrgInvoice{Org: org, Month: month, Lines: []*DailyRow{}}
	for rows.Next() {
		r := &DailyRow{}
		if err := rows.Scan(&r.Route, &r.Model, &r.PromptTokens, &r.CachedTokens,
			&r.CompletionTokens, &r.Requests, &r.Errors, &r.EstimatedUSD); err != nil {
			return nil, err
		}
		inv.Total += r.EstimatedUSD
		inv.Lines = append(inv.Lines, r)
	}
	return inv, rows.Err()
}
