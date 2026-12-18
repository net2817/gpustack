// Package console 实现控制台与开放 API（PRD F-C13）。
//
// 规则：
//  1. Web 控制台 12 视图：节点、模型、模型目录、LoRA、后端、配额、用户、计费、任务、用量、追踪、审计
//  2. 所有控制台操作均可通过 API 完成（REST）
//  3. 鉴权：管理 Key 直用（local 模式=admin）或登录会话票据（HMAC，当日有效，带角色）
//  4. 授权：A2 RBAC 四角色（admin/sre/developer/viewer）按路径+方法判档；拒绝也入审计
//  5. 操作审计：谁在何时做了什么（写操作全记录；GET 不记）
package console

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"ai-stack-cloud/internal/deployment"
	"ai-stack-cloud/internal/rbac"
	"ai-stack-cloud/internal/release"
)

// Deps 控制台依赖（由 server 注入各模块）。
type Deps struct {
	Keys []string // 允许的管理 Key（local 模式；LDAP/OIDC 模式下作为兜底/服务账号）

	// A1 统一认证（可选：nil=local 静态 Key 模式）。Authenticate(user,secret/code)。
	AuthProvider func(user, secret string) (subject, displayName string, err error)
	AuthMode     string // local / ldap / oidc（UI 登录卡文案切换；oidc 时前端跳授权端点）

	// A2 RBAC（可选：nil=不启用角色判定，登录后一律 viewer；管理 Key 直用仍为 admin）
	RoleBindings      *rbac.RoleBindings
	GroupsFromSubject func(subject string) []string

	// A4 用户/组织（可选：未注入时对应端点回 501）
	ListUsers       func() (any, error)
	CreateUser      func(raw []byte) (any, error)
	SetUserRole     func(username, role string) error
	SetUserDisabled func(username string, disabled bool) error
	DeleteUser      func(username string) error
	SetUserPassword func(username, password string) error
	UserAuth        func(username, password string) (subject, display, role string, err error)
	ListOrgs        func() (any, error)
	CreateOrg       func(raw []byte) (any, error)
	// orgusage（orgusage 包：组织成员/组/用量日聚合，参考 GPUStack 官方 model_usages 语义）
	ListOrgMembers  func(org string) (any, error)
	AddOrgMember    func(org string, raw []byte) (any, error)
	RemoveOrgMember func(org, username string) error
	ListGroups      func(org string) (any, error)
	AddGroup        func(raw []byte) (any, error)
	DeleteGroup     func(name string) error
	UsageReport     func(query string) (any, error)
	UsageRebuild    func() (any, error)
	// 组织计费：预算/费用汇总（内部额度管理=计费；不做发票/正式出账）
	SetOrgBudget    func(org string, usd float64) error
	OrgInvoice      func(org, month string) (any, error)
	InvoiceCSV      func(org, month string) (string, error)
	OrgBudgetStatus func(org string) (any, error)
	// HPO sweep（F-H-01：Create 展开网格 / run 提交 trial jobs / report 评测驱动排序）
	CreateSweep      func(raw []byte) (any, error)
	ListSweeps       func() (any, error)
	RunSweep         func(id int64) (any, error)
	SweepReport      func(id int64) (any, error)
	UpdateSweepTrial func(id int64, index int, raw []byte) (any, error)
	UpdateOrg        func(name string, maxGpus, maxJobs int) error
	DeleteOrg        func(name string) error

	ListNodes      func(labels map[string]string) (any, error)
	SetLabels      func(id string, labels map[string]string) error
	ListModels     func() (any, error)
	ImportModel    func(raw []byte) (any, error)
	DeleteModel    func(name, version string) error
	ListJobs       func() (any, error)
	SubmitJob      func(raw []byte) (any, error)
	GetJob         func(id string) (any, error)
	JobLogs        func(id, token string, tail int) (string, error)
	UsageByProject func(project string) (any, error)
	UsageByKey     func(key string) (any, error)

	// 模型目录（N-7，可选：未注入时对应端点回 501）
	ListCatalog    func(query string) (any, error)
	CatalogPrefill func(name, version string) (any, error)

	// LoRA adapter（N-6，可选：未注入时对应端点回 501）
	ListLora     func(baseModel string) (any, error)
	RegisterLora func(raw []byte) (any, error)
	DeleteLora   func(name, version string) error

	// 推理后端（GGUF 支持：列表只读）
	ListEngines func() (any, error)

	// D2 评测（可选：未注入时对应端点回 501）
	CreateEval func(model string, dataset json.RawMessage) (any, error)
	RunEval    func(id int64) (any, error)
	GetEval    func(id int64) (any, error)
	ListEvals  func() (any, error)

	// 计费（可选：未注入时对应端点回 501）
	ListPrices   func() (any, error)
	SetPrice     func(raw []byte) (any, error)
	DeletePrice  func(model string) error
	ListKeyQuota func() (any, error)
	SetKeyQuota  func(name string, remainMu int64, unlimited bool) error
	AddKeyQuota  func(name string, deltaMu int64) (any, error)

	// 项目配额管理（限额）：List=全部项目配额，Set=upsert
	ListQuota func() (any, error)
	SetQuota  func(project string, maxGpus, maxJobs int) error

	// 路由权重热更（C08 发布控制器经 cloudgw 热更）
	SetRouteWeights func(route, newModel string, newWeight, oldWeight int) error
	GetRouteWeights func(route string) (any, error)

	// 用量成本 / 卡时统计（可选：未注入回 501）
	UsageCost func(hours int) (any, error)
	GPUHours  func(hours int) (any, error)

	// 网关 API Key / LoRA 回注适配器管理（运行期，控制台界面；可选：未注入回 501）
	ListGwKeys      func() (any, error)
	UpsertGwKey     func(raw []byte) (any, error)
	DeleteGwKey     func(key string) error
	ListGwAdapters  func() (any, error)
	UpsertGwAdapter func(raw []byte) (any, error)
	DeleteGwAdapter func(adapter string) error

	// Deployment 自动扩缩策略（C06；可选：未注入回 501）
	GetDeploymentAutoscale    func(name string) (any, error)
	SetDeploymentAutoscale    func(name string, raw []byte) (any, error)
	DeleteDeploymentAutoscale func(name string) error

	// Deployment 对象（可选：未注入时对应端点回 501；模型 × 副本 × 后端参数，与模型解耦）
	ListDeployments  func() (any, error)
	CreateDeployment func(raw []byte) (any, error)
	// ApplyManifest F-D1-02 部署清单编排（raw=YAML 清单原文；返回计划与结果）
	ApplyManifest    func(raw []byte) (any, error)
	DeleteDeployment func(name string) error
	ScaleDeployment  func(name string, replicas int) (any, error)
	// F-D1-05 零停机滚动
	RollingStart  func(name, newVersion string) (any, error)
	RollingStatus func(name string) (any, error)
	RollingAbort  func(name string) (any, error)
	// F-D1-03 变体登记
	RegisterVariant   func(body string) (any, error)
	ListVariants      func(name string) (any, error)
	RestartDeployment func(name string) (any, error)

	// C08 发布单（可选：未注入时对应端点回 501）
	CreateRelease func(route, newModel string, steps []release.Step, gates release.GateCfg) (any, error)
	RunRelease    func(id int64) (any, error)
	ListReleases  func() (any, error)
	GetRelease    func(id int64) (any, error)
	AbortRelease  func(id int64) (any, error)
}

// auditEntry 审计记录。
type auditEntry struct {
	TS     string `json:"ts"`
	Key    string `json:"key"`
	Op     string `json:"op"`
	Detail string `json:"detail"`
}

// Console 控制台。
type Console struct {
	deps     Deps
	db       *sql.DB
	mu       sync.Mutex
	keys     map[string]bool
	authMode string
}

// New 创建（audit 表自迁移）。
func New(db *sql.DB, deps Deps) (*Console, error) {
	if len(deps.Keys) == 0 {
		return nil, fmt.Errorf("控制台必须配置至少一个管理 Key")
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS audit_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL, key_name TEXT NOT NULL, op TEXT NOT NULL, detail TEXT NOT NULL
	);`); err != nil {
		return nil, err
	}
	authMode := deps.AuthMode
	if authMode == "" {
		authMode = "local"
	}
	c := &Console{deps: deps, db: db, keys: map[string]bool{}, authMode: authMode}
	for _, k := range deps.Keys {
		c.keys[k] = true
	}
	return c, nil
}

// Audit 审计记录（写 DB）。
func (c *Console) Audit(keyName, op, detail string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.db.Exec(`INSERT INTO audit_log (ts, key_name, op, detail) VALUES (?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339), keyName, op, detail)
}

// AuditList 审计查询（控制台可看）。
func (c *Console) AuditList(limit int) ([]auditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := c.db.Query(`SELECT ts, key_name, op, detail FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []auditEntry
	for rows.Next() {
		var e auditEntry
		if err := rows.Scan(&e.TS, &e.Key, &e.Op, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// handleAuth A1 统一认证端点：POST /api/auth {user, secret}。
//
// 认证来源优先级：
//  1. 本地用户（A4）：UserAuth(user, secret) → (subject, display, role)
//  2. 外部 IdP（LDAP/OIDC）：AuthProvider(user, secret) → subject/display，角色按 RoleBindings 由组映射
//  3. local 管理 Key 直用：secret 命中 Keys → admin
//
// 成功返回 {session, display_name, subject, role, mode}；session 为带角色的 HMAC 会话票据（当日有效）。
func (c *Console) handleAuth(w http.ResponseWriter, r *http.Request) {
	var body struct {
		User   string `json:"user"`
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errMsg(w, 400, "body 无效")
		return
	}
	var subject, display, role string
	switch {
	case body.User != "" && c.deps.UserAuth != nil:
		sub, dn, rl, err := c.deps.UserAuth(body.User, body.Secret)
		if err != nil {
			errMsg(w, 401, "认证失败: "+err.Error())
			return
		}
		subject, display, role = sub, dn, rl
	case body.User != "" && c.deps.AuthProvider != nil:
		sub, dn, err := c.deps.AuthProvider(body.User, body.Secret)
		if err != nil {
			errMsg(w, 401, "认证失败: "+err.Error())
			return
		}
		subject, display = sub, dn
		role = rbac.Viewer
		if c.deps.RoleBindings != nil && c.deps.GroupsFromSubject != nil {
			role = c.deps.RoleBindings.Resolve(c.deps.GroupsFromSubject(sub))
		}
	default:
		// local：secret 即管理 Key（服务账号，admin）
		if !c.keys[body.Secret] {
			errMsg(w, 401, "Key 无效，请重试")
			return
		}
		subject, display, role = "key:local", "管理员", rbac.Admin
	}
	if !rbac.Valid(role) {
		role = rbac.Viewer
	}
	session := c.sessionToken(subject, role)
	if _, err := c.db.Exec(`INSERT INTO audit_log (ts, key_name, op, detail) VALUES (?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339), display, "auth.login", subject+" role="+role); err != nil {
		// 审计失败不阻断登录
		_ = err
	}
	writeJSON(w, 200, map[string]any{
		"session": session, "display_name": display, "subject": subject, "role": role, "mode": c.authMode,
	})
}

// sessionToken 会话票据：base64url(subject) + "." + role + "." + HMAC(subject|role|date)。
// 当日有效；角色随票据携带（HMAC 保护不可篡改）。
func (c *Console) sessionToken(subject, role string) string {
	sub := base64.RawURLEncoding.EncodeToString([]byte(subject))
	mac := hmac.New(sha256.New, []byte(strings.Join(sortedKeys(c.keys), ",")))
	fmt.Fprintf(mac, "%s|%s|%s", subject, role, time.Now().UTC().Format("2006-01-02"))
	return sub + "." + role + "." + hex.EncodeToString(mac.Sum(nil))
}

// parseSession 校验会话票据，返回 (subject, role, ok)。
func (c *Console) parseSession(token string) (string, string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", "", false
	}
	subB, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", false
	}
	subject, role := string(subB), parts[1]
	if !rbac.Valid(role) {
		return "", "", false
	}
	mac := hmac.New(sha256.New, []byte(strings.Join(sortedKeys(c.keys), ",")))
	fmt.Fprintf(mac, "%s|%s|%s", subject, role, time.Now().UTC().Format("2006-01-02"))
	if !hmac.Equal([]byte(parts[2]), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return "", "", false
	}
	return subject, role, true
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// auth 鉴权：管理 Key 直用（admin）或当日会话票据（带角色）。返回 (subject, role, ok)。
func (c *Console) auth(r *http.Request) (string, string, bool) {
	key := r.Header.Get("X-API-Key")
	if key == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			key = strings.TrimSpace(auth[7:])
		}
	}
	if key == "" {
		return "", "", false
	}
	if c.keys[key] {
		return key, rbac.Admin, true // 管理 Key 直用 = admin（向后兼容旧部署）
	}
	if sub, role, ok := c.parseSession(key); ok {
		return sub, role, true
	}
	return "", "", false
}

// allow RBAC 授权：按方法+路径判档（rbac.RequiredOp），角色不足拒绝。
// 全局高危（配额修改/权重热更）与用户/组织/计费/评测写操作仅 admin。
func (c *Console) allow(role, method, path string) bool {
	op, ok := rbac.RequiredOp(method, path)
	if !ok {
		return false
	}
	if rbac.IsStrictAdminOp(method, path) && role != rbac.Admin {
		return false
	}
	if method != http.MethodGet && method != http.MethodHead {
		for _, p := range []string{"/api/users", "/api/orgs", "/api/prices", "/api/keyquota", "/api/evals", "/api/gwkeys", "/api/gwadapters"} {
			if strings.HasPrefix(path, p) && role != rbac.Admin {
				return false
			}
		}
	}
	return rbac.Allow(role, op)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errMsg(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

// ServeHTTP 路由：/api/... 开放 API；/ 控制台页。
func (c *Console) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" || r.URL.Path == "/console" {
		page(w)
		return
	}
	// A1 统一认证：POST /api/auth {user,secret} → 本地用户/LDAP/OIDC/管理 Key 校验 → 发会话
	if r.URL.Path == "/api/auth" && r.Method == http.MethodPost {
		c.handleAuth(w, r)
		return
	}
	if r.URL.Path == "/api/auth/mode" && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"` + c.authMode + `"}`))
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		http.NotFound(w, r)
		return
	}
	subject, role, ok := c.auth(r)
	if !ok {
		errMsg(w, 401, "管理 Key 无效（X-API-Key）")
		return
	}
	// A2 RBAC：认证之后、处理之前判角色（拒绝也留痕）
	if !c.allow(role, r.Method, r.URL.Path) {
		c.Audit(subject, "rbac.deny", r.Method+" "+r.URL.Path+" role="+role)
		errMsg(w, 403, "权限不足：角色 "+role+" 不可执行 "+r.Method+" "+r.URL.Path)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		c.handleGet(w, r, subject)
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		c.handleMutate(w, r, subject)
	default:
		errMsg(w, 405, "不支持的方法")
	}
}

func (c *Console) handleGet(w http.ResponseWriter, r *http.Request, key string) {
	path := strings.TrimPrefix(r.URL.Path, "/api/")
	switch {
	case path == "nodes":
		v, err := c.deps.ListNodes(nil)
		c.ok(w, key, "nodes.list", v, err)
	case path == "models":
		v, err := c.deps.ListModels()
		c.ok(w, key, "models.list", v, err)
	case path == "jobs":
		v, err := c.deps.ListJobs()
		c.ok(w, key, "jobs.list", v, err)
	case strings.HasPrefix(path, "jobs/"):
		id := strings.TrimPrefix(path, "jobs/")
		if strings.HasSuffix(id, "/logs") {
			// F-T-03：dev/train 环境日志默认 token 鉴权（?token= 或 X-Job-Token 头）
			token := r.URL.Query().Get("token")
			if token == "" {
				token = r.Header.Get("X-Job-Token")
			}
			v, err := c.deps.JobLogs(strings.TrimSuffix(id, "/logs"), token, 200)
			c.okText(w, key, "jobs.logs", v, err)
			return
		}
		v, err := c.deps.GetJob(id)
		c.ok(w, key, "jobs.get", v, err)
	case path == "usage/project":
		v, err := c.deps.UsageByProject(r.URL.Query().Get("project"))
		c.ok(w, key, "usage.project", v, err)
	case path == "usage/key":
		v, err := c.deps.UsageByKey(r.URL.Query().Get("key"))
		c.ok(w, key, "usage.key", v, err)
	case path == "usage/cost":
		if c.deps.UsageCost == nil {
			errMsg(w, 501, "成本统计未启用（server 未注入 usageCost）")
			return
		}
		v, err := c.deps.UsageCost(queryHours(r))
		c.ok(w, key, "usage.cost", v, err)
	case path == "usage/gpuhours":
		if c.deps.GPUHours == nil {
			errMsg(w, 501, "卡时统计未启用（server 未注入 deployment）")
			return
		}
		v, err := c.deps.GPUHours(queryHours(r))
		c.ok(w, key, "usage.gpuhours", v, err)
	case path == "engines":
		if c.deps.ListEngines == nil {
			errMsg(w, 501, "后端注册表未启用（server 未注入 engines）")
			return
		}
		v, err := c.deps.ListEngines()
		c.ok(w, key, "engines.list", v, err)
	case path == "quota":
		if c.deps.ListQuota == nil {
			errMsg(w, 501, "配额管理未启用（server 未注入 quota）")
			return
		}
		v, err := c.deps.ListQuota()
		c.ok(w, key, "quota.list", v, err)
	case path == "audit":
		v, err := c.AuditList(200)
		c.ok(w, key, "audit.list", v, err)
	case path == "catalog":
		if c.deps.ListCatalog == nil {
			errMsg(w, 501, "模型目录未启用（server 未注入 catalog）")
			return
		}
		v, err := c.deps.ListCatalog(r.URL.Query().Get("q"))
		c.ok(w, key, "catalog.list", v, err)
	case strings.HasPrefix(path, "catalog/") && strings.HasSuffix(path, "/prefill"):
		if c.deps.CatalogPrefill == nil {
			errMsg(w, 501, "模型目录未启用（server 未注入 catalog）")
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(path, "catalog/"), "/prefill")
		v, err := c.deps.CatalogPrefill(name, r.URL.Query().Get("version"))
		c.ok(w, key, "catalog.prefill", v, err)
	case path == "lora":
		if c.deps.ListLora == nil {
			errMsg(w, 501, "LoRA 注册表未启用（server 未注入 lora）")
			return
		}
		v, err := c.deps.ListLora(r.URL.Query().Get("base_model"))
		c.ok(w, key, "lora.list", v, err)
	case path == "users":
		if c.deps.ListUsers == nil {
			errMsg(w, 501, "用户管理未启用（server 未注入 users）")
			return
		}
		v, err := c.deps.ListUsers()
		c.ok(w, key, "users.list", v, err)
	case path == "orgs":
		if c.deps.ListOrgs == nil {
			errMsg(w, 501, "组织管理未启用（server 未注入 orgs）")
			return
		}
		v, err := c.deps.ListOrgs()
		c.ok(w, key, "orgs.list", v, err)
	case path == "usage/report":
		// orgusage 日聚合查询（?group_by=date|user|api_key|route|model|organization&from&to&org&key&scope）
		if c.deps.UsageReport == nil {
			errMsg(w, 501, "用量聚合未启用（server 未注入 orgusage）")
			return
		}
		v, err := c.deps.UsageReport(r.URL.RawQuery)
		c.ok(w, key, "usage.report", v, err)
	case strings.HasPrefix(path, "orgs/") && strings.HasSuffix(path, "/members"):
		// GET 组织成员列表
		if c.deps.ListOrgMembers == nil {
			errMsg(w, 501, "组织成员未启用（server 未注入 orgusage）")
			return
		}
		org := strings.TrimSuffix(strings.TrimPrefix(path, "orgs/"), "/members")
		v, err := c.deps.ListOrgMembers(org)
		c.ok(w, key, "orgs.members.list", v, err)
	case strings.HasPrefix(path, "orgs/") && strings.HasSuffix(path, "/groups"):
		// GET 组织用户组列表
		if c.deps.ListGroups == nil {
			errMsg(w, 501, "用户组未启用（server 未注入 orgusage）")
			return
		}
		org := strings.TrimSuffix(strings.TrimPrefix(path, "orgs/"), "/groups")
		v, err := c.deps.ListGroups(org)
		c.ok(w, key, "orgs.groups.list", v, err)
	case path == "hpo/sweeps":
		if c.deps.ListSweeps == nil {
			errMsg(w, 501, "HPO 未启用（server 未注入 hpo）")
			return
		}
		v, err := c.deps.ListSweeps()
		c.ok(w, key, "hpo.sweeps.list", v, err)
	case strings.HasPrefix(path, "hpo/sweeps/") && strings.HasSuffix(path, "/report"):
		if c.deps.SweepReport == nil {
			errMsg(w, 501, "HPO 未启用（server 未注入 hpo）")
			return
		}
		idStr := strings.TrimSuffix(strings.TrimPrefix(path, "hpo/sweeps/"), "/report")
		var id int64
		fmt.Sscanf(idStr, "%d", &id)
		v, err := c.deps.SweepReport(id)
		c.ok(w, key, "hpo.sweeps.report", v, err)
	case strings.HasPrefix(path, "orgs/") && strings.HasSuffix(path, "/invoice"):
		// GET 组织月度费用汇总（内部对账视图，非发票；?month=YYYY-MM，空=当月）
		if c.deps.OrgInvoice == nil {
			errMsg(w, 501, "组织账单未启用（server 未注入 orgusage）")
			return
		}
		org := strings.TrimSuffix(strings.TrimPrefix(path, "orgs/"), "/invoice")
		if r.URL.Query().Get("format") == "csv" && c.deps.InvoiceCSV != nil {
			// 计费报表 CSV 导出（内部对账口径；month=YYYY-MM）
			csvData, err := c.deps.InvoiceCSV(org, r.URL.Query().Get("month"))
			if err != nil {
				errMsg(w, 500, err.Error())
				return
			}
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=invoice-%s.csv", org))
			_, _ = w.Write([]byte(csvData))
			return
		}
		v, err := c.deps.OrgInvoice(org, r.URL.Query().Get("month"))
		c.ok(w, key, "orgs.invoice", v, err)
	case strings.HasPrefix(path, "orgs/") && strings.HasSuffix(path, "/budget"):
		// GET 组织预算状态（当月已用/预算/是否触顶）
		if c.deps.OrgBudgetStatus == nil {
			errMsg(w, 501, "组织预算未启用（server 未注入 orgusage）")
			return
		}
		org := strings.TrimSuffix(strings.TrimPrefix(path, "orgs/"), "/budget")
		v, err := c.deps.OrgBudgetStatus(org)
		c.ok(w, key, "orgs.budget.get", v, err)
	case path == "evals":
		if c.deps.ListEvals == nil {
			errMsg(w, 501, "评测未启用（server 未注入 evals）")
			return
		}
		v, err := c.deps.ListEvals()
		c.ok(w, key, "evals.list", v, err)
	case strings.HasPrefix(path, "evals/"):
		if c.deps.GetEval == nil {
			errMsg(w, 501, "评测未启用（server 未注入 evals）")
			return
		}
		id, err := parseID(strings.TrimPrefix(path, "evals/"))
		if err != nil {
			errMsg(w, 400, "评测 id 无效: "+err.Error())
			return
		}
		v, err := c.deps.GetEval(id)
		c.ok(w, key, "evals.get", v, err)
	case path == "prices":
		if c.deps.ListPrices == nil {
			errMsg(w, 501, "计费未启用（server 未注入 billing）")
			return
		}
		v, err := c.deps.ListPrices()
		c.ok(w, key, "prices.list", v, err)
	case path == "keyquota":
		if c.deps.ListKeyQuota == nil {
			errMsg(w, 501, "计费未启用（server 未注入 billing）")
			return
		}
		v, err := c.deps.ListKeyQuota()
		c.ok(w, key, "keyquota.list", v, err)
	case path == "gwkeys":
		if c.deps.ListGwKeys == nil {
			errMsg(w, 501, "网关 Key 管理未启用（server 未注入 gwadmin）")
			return
		}
		v, err := c.deps.ListGwKeys()
		c.ok(w, key, "gwkeys.list", v, err)
	case path == "gwadapters":
		if c.deps.ListGwAdapters == nil {
			errMsg(w, 501, "网关 Adapter 管理未启用（server 未注入 gwadmin）")
			return
		}
		v, err := c.deps.ListGwAdapters()
		c.ok(w, key, "gwadapters.list", v, err)
	case path == "deployments":
		if c.deps.ListDeployments == nil {
			errMsg(w, 501, "Deployment 未启用（server 未注入 deployment）")
			return
		}
		v, err := c.deps.ListDeployments()
		c.ok(w, key, "deployments.list", v, err)
	case strings.HasPrefix(path, "deployments/") && strings.HasSuffix(path, "/autoscale"):
		if c.deps.GetDeploymentAutoscale == nil {
			errMsg(w, 501, "自动扩缩未启用（server 未注入 deployment）")
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(path, "deployments/"), "/autoscale")
		v, err := c.deps.GetDeploymentAutoscale(name)
		c.ok(w, key, "deployments.autoscale.get", v, err)
	case strings.HasPrefix(path, "deployments/") && strings.HasSuffix(path, "/rolling"):
		// F-D1-05 滚动状态查询
		if c.deps.RollingStatus == nil {
			errMsg(w, 501, "滚动升级未启用（server 未注入 deployment）")
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(path, "deployments/"), "/rolling")
		v, err := c.deps.RollingStatus(name)
		c.ok(w, key, "deployments.rolling.get", v, err)
	case strings.HasPrefix(path, "models/") && strings.HasSuffix(path, "/variants"):
		// F-D1-03 变体列表
		if c.deps.ListVariants == nil {
			errMsg(w, 501, "变体路由未启用（server 未注入 modelctl）")
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(path, "models/"), "/variants")
		v, err := c.deps.ListVariants(name)
		c.ok(w, key, "models.variants.get", v, err)
	case strings.HasPrefix(path, "deployments/"):
		if c.deps.ListDeployments == nil {
			errMsg(w, 501, "Deployment 未启用（server 未注入 deployment）")
			return
		}
		// GET /api/deployments/<name>：列表里按名过滤（保持单一 deps 面，不新增 GetDeployment）
		v, err := c.deps.ListDeployments()
		if err != nil {
			errMsg(w, 500, err.Error())
			return
		}
		name := strings.TrimPrefix(path, "deployments/")
		if arr, ok := v.([]*deployment.Deployment); ok {
			for _, d := range arr {
				if d.Spec.Name == name {
					writeJSON(w, 200, d)
					return
				}
			}
			errMsg(w, 404, "部署 "+name+" 不存在")
			return
		}
		c.ok(w, key, "deployments.get", v, err)
	case path == "releases":
		if c.deps.ListReleases == nil {
			errMsg(w, 501, "发布控制器未启用（server 未注入 release）")
			return
		}
		v, err := c.deps.ListReleases()
		c.ok(w, key, "releases.list", v, err)
	case path == "releases/weights":
		if c.deps.GetRouteWeights == nil {
			errMsg(w, 501, "权重查询未启用（网关未配置）")
			return
		}
		v, err := c.deps.GetRouteWeights(r.URL.Query().Get("route"))
		c.ok(w, key, "releases.weights.get", v, err)
	case strings.HasPrefix(path, "releases/"):
		if c.deps.GetRelease == nil {
			errMsg(w, 501, "发布控制器未启用（server 未注入 release）")
			return
		}
		id, err := parseID(strings.TrimPrefix(path, "releases/"))
		if err != nil {
			errMsg(w, 400, "发布 id 无效: "+err.Error())
			return
		}
		v, err := c.deps.GetRelease(id)
		c.ok(w, key, "releases.get", v, err)
	default:
		errMsg(w, 404, "未知 API: "+path)
	}
}

func (c *Console) handleMutate(w http.ResponseWriter, r *http.Request, key string) {
	path := strings.TrimPrefix(r.URL.Path, "/api/")
	defer r.Body.Close()
	switch {
	case strings.HasPrefix(path, "nodes/") && strings.HasSuffix(path, "/labels"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "nodes/"), "/labels")
		var labels map[string]string
		if err := json.NewDecoder(r.Body).Decode(&labels); err != nil {
			errMsg(w, 400, "labels JSON 无效: "+err.Error())
			return
		}
		err := c.deps.SetLabels(id, labels)
		c.mut(w, r, key, "nodes.set_labels", fmt.Sprintf("node=%s labels=%v", id, labels), err)
	case path == "models":
		body := readAll(r)
		v, err := c.deps.ImportModel(body)
		c.mutJSON(w, r, key, "models.import", string(body), v, err)
	case strings.HasPrefix(path, "models/") && strings.HasSuffix(path, "/variants") && len(strings.Split(strings.TrimPrefix(path, "models/"), "/")) == 2:
		// F-D1-03 变体登记：POST /api/models/<name>/variants
		if c.deps.RegisterVariant == nil {
			errMsg(w, 501, "变体路由未启用（server 未注入 modelctl）")
			return
		}
		body := readAll(r)
		v, err := c.deps.RegisterVariant(string(body))
		c.mutJSON(w, r, key, "models.variants.register", string(body), v, err)
	case strings.HasPrefix(path, "models/"):
		rest := strings.TrimPrefix(path, "models/") // name/version
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			errMsg(w, 400, "路径应为 /api/models/<name>/<version>")
			return
		}
		err := c.deps.DeleteModel(parts[0], parts[1])
		c.mut(w, r, key, "models.delete", rest, err)
	case path == "jobs":
		body := readAll(r)
		v, err := c.deps.SubmitJob(body)
		c.mutJSON(w, r, key, "jobs.submit", string(body), v, err)
	case strings.HasPrefix(path, "quota/"):
		if c.deps.SetQuota == nil {
			errMsg(w, 501, "配额管理未启用（server 未注入 quota）")
			return
		}
		project := strings.TrimPrefix(path, "quota/")
		var body struct {
			MaxGpus int `json:"max_gpus"`
			MaxJobs int `json:"max_jobs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {max_gpus, max_jobs}: "+err.Error())
			return
		}
		if project == "" || body.MaxGpus < 0 || body.MaxJobs < 0 {
			errMsg(w, 400, "project 与 max_gpus/max_jobs（≥0，0=不限）必填")
			return
		}
		err := c.deps.SetQuota(project, body.MaxGpus, body.MaxJobs)
		c.mut(w, r, key, "quota.set", fmt.Sprintf("project=%s max_gpus=%d max_jobs=%d", project, body.MaxGpus, body.MaxJobs), err)
	case path == "lora":
		if c.deps.RegisterLora == nil {
			errMsg(w, 501, "LoRA 注册表未启用（server 未注入 lora）")
			return
		}
		body := readAll(r)
		v, err := c.deps.RegisterLora(body)
		c.mutJSON(w, r, key, "lora.register", string(body), v, err)
	case strings.HasPrefix(path, "lora/"):
		if c.deps.DeleteLora == nil {
			errMsg(w, 501, "LoRA 注册表未启用（server 未注入 lora）")
			return
		}
		rest := strings.TrimPrefix(path, "lora/") // name/version
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			errMsg(w, 400, "路径应为 /api/lora/<name>/<version>")
			return
		}
		err := c.deps.DeleteLora(parts[0], parts[1])
		c.mut(w, r, key, "lora.delete", rest, err)
	case path == "users":
		if c.deps.CreateUser == nil {
			errMsg(w, 501, "用户管理未启用（server 未注入 users）")
			return
		}
		body := readAll(r)
		v, err := c.deps.CreateUser(body)
		c.mutJSON(w, r, key, "users.create", userAuditDetail(body), v, err)
	case strings.HasPrefix(path, "users/"):
		c.handleUserAction(w, r, key, strings.TrimPrefix(path, "users/"))
	case path == "hpo/sweeps":
		if c.deps.CreateSweep == nil {
			errMsg(w, 501, "HPO 未启用（server 未注入 hpo）")
			return
		}
		body := readAll(r)
		v, err := c.deps.CreateSweep(body)
		c.mutJSON(w, r, key, "hpo.sweeps.create", string(body), v, err)
	case strings.HasPrefix(path, "hpo/sweeps/") && strings.HasSuffix(path, "/run"):
		if c.deps.RunSweep == nil {
			errMsg(w, 501, "HPO 未启用（server 未注入 hpo）")
			return
		}
		idStr := strings.TrimSuffix(strings.TrimPrefix(path, "hpo/sweeps/"), "/run")
		var id int64
		fmt.Sscanf(idStr, "%d", &id)
		v, err := c.deps.RunSweep(id)
		c.mutJSON(w, r, key, "hpo.sweeps.run", "sweep="+idStr, v, err)
	case strings.HasPrefix(path, "hpo/sweeps/") && strings.HasSuffix(path, "/trial"):
		// POST 更新试验结果 {index, status, metrics...}
		if c.deps.UpdateSweepTrial == nil {
			errMsg(w, 501, "HPO 未启用（server 未注入 hpo）")
			return
		}
		idStr := strings.TrimSuffix(strings.TrimPrefix(path, "hpo/sweeps/"), "/trial")
		var id int64
		fmt.Sscanf(idStr, "%d", &id)
		body := readAll(r)
		v, err := c.deps.UpdateSweepTrial(id, -1, body)
		c.mutJSON(w, r, key, "hpo.sweeps.trial.update", "sweep="+idStr, v, err)
	case path == "usage/rebuild":
		// 从 request_traces 全量重建日聚合（管理面维护操作，审计留痕）
		if c.deps.UsageRebuild == nil {
			errMsg(w, 501, "用量聚合未启用（server 未注入 orgusage）")
			return
		}
		v, err := c.deps.UsageRebuild()
		c.mutJSON(w, r, key, "usage.rebuild", "rebuild model_usage_daily", v, err)
	case path == "orgs":
		if c.deps.CreateOrg == nil {
			errMsg(w, 501, "组织管理未启用（server 未注入 orgs）")
			return
		}
		body := readAll(r)
		v, err := c.deps.CreateOrg(body)
		c.mutJSON(w, r, key, "orgs.create", string(body), v, err)
	case strings.HasPrefix(path, "orgs/") && strings.HasSuffix(path, "/budget"):
		// POST 设置组织月度预算 {budget_usd}（0=不限）
		if c.deps.SetOrgBudget == nil {
			errMsg(w, 501, "组织预算未启用（server 未注入 orgusage）")
			return
		}
		org := strings.TrimSuffix(strings.TrimPrefix(path, "orgs/"), "/budget")
		var body struct {
			BudgetUSD float64 `json:"budget_usd"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {budget_usd}: "+err.Error())
			return
		}
		err := c.deps.SetOrgBudget(org, body.BudgetUSD)
		c.mut(w, r, key, "orgs.budget.set", fmt.Sprintf("org=%s budget_usd=%.2f", org, body.BudgetUSD), err)
	case strings.HasPrefix(path, "orgs/") && strings.HasSuffix(path, "/members"):
		// POST 加成员 / DELETE 移除（orgs/<org>/members）
		org := strings.TrimSuffix(strings.TrimPrefix(path, "orgs/"), "/members")
		if r.Method == http.MethodDelete {
			if c.deps.RemoveOrgMember == nil {
				errMsg(w, 501, "组织成员未启用（server 未注入 orgusage）")
				return
			}
			var body struct {
				Username string `json:"username"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Username == "" {
				errMsg(w, 400, "body 应为 {username}")
				return
			}
			err := c.deps.RemoveOrgMember(org, body.Username)
			c.mut(w, r, key, "orgs.members.remove", "org="+org+" user="+body.Username, err)
			return
		}
		if c.deps.AddOrgMember == nil {
			errMsg(w, 501, "组织成员未启用（server 未注入 orgusage）")
			return
		}
		body := readAll(r)
		v, err := c.deps.AddOrgMember(org, body)
		c.mutJSON(w, r, key, "orgs.members.add", "org="+org+" "+string(body), v, err)
	case strings.HasPrefix(path, "groups") && !strings.Contains(path, "/"):
		if c.deps.AddGroup == nil {
			errMsg(w, 501, "用户组未启用（server 未注入 orgusage）")
			return
		}
		body := readAll(r)
		v, err := c.deps.AddGroup(body)
		c.mutJSON(w, r, key, "groups.create", string(body), v, err)
	case strings.HasPrefix(path, "groups/"):
		name := strings.TrimPrefix(path, "groups/")
		if c.deps.DeleteGroup == nil {
			errMsg(w, 501, "用户组未启用（server 未注入 orgusage）")
			return
		}
		err := c.deps.DeleteGroup(name)
		c.mut(w, r, key, "groups.delete", name, err)
	case strings.HasPrefix(path, "orgs/"):
		name := strings.TrimPrefix(path, "orgs/")
		if name == "" || strings.Contains(name, "/") {
			errMsg(w, 400, "路径应为 /api/orgs/<name>")
			return
		}
		if r.Method == http.MethodDelete {
			if c.deps.DeleteOrg == nil {
				errMsg(w, 501, "组织管理未启用（server 未注入 orgs）")
				return
			}
			err := c.deps.DeleteOrg(name)
			c.mut(w, r, key, "orgs.delete", name, err)
			return
		}
		if c.deps.UpdateOrg == nil {
			errMsg(w, 501, "组织管理未启用（server 未注入 orgs）")
			return
		}
		var body struct {
			MaxGpus int `json:"max_gpus"`
			MaxJobs int `json:"max_jobs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {max_gpus, max_jobs}: "+err.Error())
			return
		}
		err := c.deps.UpdateOrg(name, body.MaxGpus, body.MaxJobs)
		c.mut(w, r, key, "orgs.update", fmt.Sprintf("org=%s max_gpus=%d max_jobs=%d", name, body.MaxGpus, body.MaxJobs), err)
	case path == "evals":
		if c.deps.CreateEval == nil {
			errMsg(w, 501, "评测未启用（server 未注入 evals）")
			return
		}
		var body struct {
			Model   string          `json:"model"`
			Dataset json.RawMessage `json:"dataset"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {model, dataset}: "+err.Error())
			return
		}
		if body.Model == "" || len(body.Dataset) == 0 {
			errMsg(w, 400, "model 与 dataset 必填（dataset=[{prompt,expected}]）")
			return
		}
		v, err := c.deps.CreateEval(body.Model, body.Dataset)
		c.mutJSON(w, r, key, "evals.create", fmt.Sprintf("model=%s dataset_bytes=%d", body.Model, len(body.Dataset)), v, err)
	case strings.HasPrefix(path, "evals/"):
		if c.deps.RunEval == nil {
			errMsg(w, 501, "评测未启用（server 未注入 evals）")
			return
		}
		rest := strings.TrimPrefix(path, "evals/")
		if !strings.HasSuffix(rest, "/run") {
			errMsg(w, 404, "未知写操作: "+path)
			return
		}
		id, err := parseID(strings.TrimSuffix(rest, "/run"))
		if err != nil {
			errMsg(w, 400, "评测 id 无效: "+err.Error())
			return
		}
		v, err := c.deps.RunEval(id)
		c.mutJSON(w, r, key, "evals.run", fmt.Sprintf("eval=%d", id), v, err)
	case path == "prices":
		if c.deps.SetPrice == nil {
			errMsg(w, 501, "计费未启用（server 未注入 billing）")
			return
		}
		body := readAll(r)
		v, err := c.deps.SetPrice(body)
		c.mutJSON(w, r, key, "prices.set", string(body), v, err)
	case strings.HasPrefix(path, "prices/"):
		if c.deps.DeletePrice == nil {
			errMsg(w, 501, "计费未启用（server 未注入 billing）")
			return
		}
		model := strings.TrimPrefix(path, "prices/")
		err := c.deps.DeletePrice(model)
		c.mut(w, r, key, "prices.delete", model, err)
	case path == "keyquota":
		if c.deps.SetKeyQuota == nil {
			errMsg(w, 501, "计费未启用（server 未注入 billing）")
			return
		}
		var body struct {
			Name      string `json:"name"`
			RemainMu  int64  `json:"remain_mu"`
			Unlimited bool   `json:"unlimited"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {name, remain_mu, unlimited}: "+err.Error())
			return
		}
		if body.Name == "" {
			errMsg(w, 400, "name 必填")
			return
		}
		err := c.deps.SetKeyQuota(body.Name, body.RemainMu, body.Unlimited)
		c.mut(w, r, key, "keyquota.set", fmt.Sprintf("key=%s remain_mu=%d unlimited=%v", body.Name, body.RemainMu, body.Unlimited), err)
	case strings.HasPrefix(path, "keyquota/"):
		if c.deps.AddKeyQuota == nil {
			errMsg(w, 501, "计费未启用（server 未注入 billing）")
			return
		}
		rest := strings.TrimPrefix(path, "keyquota/")
		if !strings.HasSuffix(rest, "/topup") {
			errMsg(w, 404, "未知写操作: "+path)
			return
		}
		name := strings.TrimSuffix(rest, "/topup")
		var body struct {
			DeltaMu int64 `json:"delta_mu"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {delta_mu}: "+err.Error())
			return
		}
		v, err := c.deps.AddKeyQuota(name, body.DeltaMu)
		c.mutJSON(w, r, key, "keyquota.topup", fmt.Sprintf("key=%s delta_mu=%d", name, body.DeltaMu), v, err)
	case strings.HasPrefix(path, "catalog/") && strings.HasSuffix(path, "/deploy"):
		// 一键部署：目录预填（Prefill）→ 导入模型（后台预下载）→ 创建 Deployment（模型就绪后控制器自动拉起副本）
		if c.deps.CatalogPrefill == nil || c.deps.ImportModel == nil || c.deps.CreateDeployment == nil {
			errMsg(w, 501, "一键部署未启用（catalog / deployment 未注入）")
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(path, "catalog/"), "/deploy")
		var body struct {
			Version        string  `json:"version"`
			Replicas       int     `json:"replicas"`
			GPUsPerReplica int     `json:"gpus_per_replica"`
			CtxLen         int     `json:"ctx_len"`
			GpuMemUtil     float64 `json:"gpu_mem_util"`
			DeployName     string  `json:"name"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err.Error() != "EOF" {
				errMsg(w, 400, "body 无效: "+err.Error())
				return
			}
		}
		if body.Version == "" {
			body.Version = time.Now().UTC().Format("20060102")
		}
		if body.Replicas <= 0 {
			body.Replicas = 1
		}
		pv, err := c.deps.CatalogPrefill(name, body.Version)
		if err != nil {
			errMsg(w, 500, "目录预填失败: "+err.Error())
			return
		}
		metaRaw, err := json.Marshal(pv)
		if err != nil {
			errMsg(w, 500, "预填序列化失败: "+err.Error())
			return
		}
		var meta struct {
			Name    string `json:"name"`
			Version string `json:"version"`
			Engine  string `json:"engine"`
		}
		_ = json.Unmarshal(metaRaw, &meta)
		// 1) 导入模型（已存在则忽略，继续部署）
		if _, ierr := c.deps.ImportModel(metaRaw); ierr != nil && !strings.Contains(ierr.Error(), "已存在") {
			errMsg(w, 500, "导入模型失败: "+ierr.Error())
			return
		}
		// 2) 创建 Deployment
		depName := body.DeployName
		if depName == "" {
			depName = meta.Name
		}
		spec := deployment.Spec{
			Name: depName, Model: meta.Name, Version: body.Version, Engine: meta.Engine,
			Replicas: body.Replicas, GPUsPerReplica: body.GPUsPerReplica, CtxLen: body.CtxLen, GpuMemUtil: body.GpuMemUtil,
		}
		depRaw, _ := json.Marshal(spec)
		dv, derr := c.deps.CreateDeployment(depRaw)
		c.Audit(key, "catalog.deploy", fmt.Sprintf("catalog=%s version=%s deploy=%s replicas=%d", name, body.Version, depName, body.Replicas))
		if derr != nil {
			errMsg(w, 500, derr.Error())
			return
		}
		writeJSON(w, 200, dv)
	case path == "deployments":
		if c.deps.CreateDeployment == nil {
			errMsg(w, 501, "Deployment 未启用（server 未注入 deployment）")
			return
		}
		body := readAll(r)
		v, err := c.deps.CreateDeployment(body)
		c.mutJSON(w, r, key, "deployments.create", string(body), v, err)
	case path == "manifests":
		// F-D1-02 部署清单：一个 YAML 声明模型×引擎×资源×路由，提交→编排（审计含原文摘要）
		if c.deps.ApplyManifest == nil {
			errMsg(w, 501, "清单编排未启用（server 未注入 manifest）")
			return
		}
		body := readAll(r)
		v, err := c.deps.ApplyManifest(body)
		audit := string(body)
		if len(audit) > 300 {
			audit = audit[:300] + "…"
		}
		c.mutJSON(w, r, key, "manifests.apply", audit, v, err)
	case strings.HasPrefix(path, "deployments/"):
		rest := strings.TrimPrefix(path, "deployments/")
		switch {
		case strings.HasSuffix(rest, "/autoscale"):
			name := strings.TrimSuffix(rest, "/autoscale")
			if r.Method == http.MethodDelete {
				if c.deps.DeleteDeploymentAutoscale == nil {
					errMsg(w, 501, "自动扩缩未启用（server 未注入 deployment）")
					return
				}
				err := c.deps.DeleteDeploymentAutoscale(name)
				c.mut(w, r, key, "deployments.autoscale.delete", "deployment="+name, err)
				return
			}
			if c.deps.SetDeploymentAutoscale == nil {
				errMsg(w, 501, "自动扩缩未启用（server 未注入 deployment）")
				return
			}
			body := readAll(r)
			v, err := c.deps.SetDeploymentAutoscale(name, body)
			c.mutJSON(w, r, key, "deployments.autoscale.set", "deployment="+name+" "+string(body), v, err)
		case strings.HasSuffix(rest, "/rolling"):
			// F-D1-05 零停机滚动升级
			name := strings.TrimSuffix(rest, "/rolling")
			if r.Method == http.MethodDelete {
				if c.deps.RollingAbort == nil {
					errMsg(w, 501, "滚动升级未启用（server 未注入 deployment）")
					return
				}
				v, err := c.deps.RollingAbort(name)
				c.mutJSON(w, r, key, "deployments.rolling.abort", "deployment="+name, v, err)
				return
			}
			if c.deps.RollingStart == nil {
				errMsg(w, 501, "滚动升级未启用（server 未注入 deployment）")
				return
			}
			var body struct {
				NewVersion string `json:"new_version"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				errMsg(w, 400, "body 应为 {new_version}: "+err.Error())
				return
			}
			if body.NewVersion == "" {
				errMsg(w, 400, "new_version 必填")
				return
			}
			v, err := c.deps.RollingStart(name, body.NewVersion)
			c.mutJSON(w, r, key, "deployments.rolling.start", "deployment="+name+" version="+body.NewVersion, v, err)
		case strings.HasSuffix(rest, "/scale"):
			if c.deps.ScaleDeployment == nil {
				errMsg(w, 501, "Deployment 未启用（server 未注入 deployment）")
				return
			}
			name := strings.TrimSuffix(rest, "/scale")
			var body struct {
				Replicas int `json:"replicas"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				errMsg(w, 400, "body 应为 {replicas}: "+err.Error())
				return
			}
			if body.Replicas < 0 || body.Replicas > 64 {
				errMsg(w, 400, "replicas 须在 0-64（0=缩到 0）")
				return
			}
			v, err := c.deps.ScaleDeployment(name, body.Replicas)
			c.mutJSON(w, r, key, "deployments.scale", fmt.Sprintf("deployment=%s replicas=%d", name, body.Replicas), v, err)
		case strings.HasSuffix(rest, "/restart"):
			if c.deps.RestartDeployment == nil {
				errMsg(w, 501, "Deployment 未启用（server 未注入 deployment）")
				return
			}
			name := strings.TrimSuffix(rest, "/restart")
			v, err := c.deps.RestartDeployment(name)
			c.mutJSON(w, r, key, "deployments.restart", "deployment="+name, v, err)
		case r.Method == http.MethodDelete && !strings.Contains(rest, "/"):
			if c.deps.DeleteDeployment == nil {
				errMsg(w, 501, "Deployment 未启用（server 未注入 deployment）")
				return
			}
			err := c.deps.DeleteDeployment(rest)
			c.mut(w, r, key, "deployments.delete", rest, err)
		default:
			errMsg(w, 404, "未知写操作: "+path)
		}
	case path == "gwkeys":
		if c.deps.UpsertGwKey == nil {
			errMsg(w, 501, "网关 Key 管理未启用（server 未注入 gwadmin）")
			return
		}
		body := readAll(r)
		v, err := c.deps.UpsertGwKey(body)
		c.mutJSON(w, r, key, "gwkeys.upsert", gwKeyAuditDetail(body), v, err)
	case strings.HasPrefix(path, "gwkeys/"):
		if r.Method != http.MethodDelete {
			errMsg(w, 405, "仅支持 DELETE /api/gwkeys/<key>")
			return
		}
		if c.deps.DeleteGwKey == nil {
			errMsg(w, 501, "网关 Key 管理未启用（server 未注入 gwadmin）")
			return
		}
		k := strings.TrimPrefix(path, "gwkeys/")
		err := c.deps.DeleteGwKey(k)
		c.mut(w, r, key, "gwkeys.delete", "key="+maskTail(k), err)
	case path == "gwadapters":
		if c.deps.UpsertGwAdapter == nil {
			errMsg(w, 501, "网关 Adapter 管理未启用（server 未注入 gwadmin）")
			return
		}
		body := readAll(r)
		v, err := c.deps.UpsertGwAdapter(body)
		c.mutJSON(w, r, key, "gwadapters.upsert", string(body), v, err)
	case strings.HasPrefix(path, "gwadapters/"):
		if r.Method != http.MethodDelete {
			errMsg(w, 405, "仅支持 DELETE /api/gwadapters/<adapter>")
			return
		}
		if c.deps.DeleteGwAdapter == nil {
			errMsg(w, 501, "网关 Adapter 管理未启用（server 未注入 gwadmin）")
			return
		}
		a := strings.TrimPrefix(path, "gwadapters/")
		err := c.deps.DeleteGwAdapter(a)
		c.mut(w, r, key, "gwadapters.delete", "adapter="+a, err)
	case path == "releases/weights":
		if c.deps.SetRouteWeights == nil {
			errMsg(w, 501, "权重热更未启用（网关未配置）")
			return
		}
		var body struct {
			Route     string `json:"route"`
			NewModel  string `json:"new_model"`
			NewWeight int    `json:"new_weight"`
			OldWeight int    `json:"old_weight"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {route, new_model, new_weight, old_weight}: "+err.Error())
			return
		}
		if body.Route == "" || body.NewModel == "" {
			errMsg(w, 400, "route 与 new_model 必填")
			return
		}
		err := c.deps.SetRouteWeights(body.Route, body.NewModel, body.NewWeight, body.OldWeight)
		c.mut(w, r, key, "releases.weights", fmt.Sprintf("route=%s new_model=%s new_weight=%d old_weight=%d", body.Route, body.NewModel, body.NewWeight, body.OldWeight), err)
	case path == "releases":
		if c.deps.CreateRelease == nil {
			errMsg(w, 501, "发布控制器未启用（server 未注入 release）")
			return
		}
		var body struct {
			Route    string          `json:"route"`
			NewModel string          `json:"new_model"`
			Steps    []release.Step  `json:"steps"`
			Gates    release.GateCfg `json:"gates"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {route, new_model, steps, gates}: "+err.Error())
			return
		}
		v, err := c.deps.CreateRelease(body.Route, body.NewModel, body.Steps, body.Gates)
		c.mutJSON(w, r, key, "releases.create", fmt.Sprintf("route=%s new_model=%s steps=%d", body.Route, body.NewModel, len(body.Steps)), v, err)
	case strings.HasPrefix(path, "releases/"):
		rest := strings.TrimPrefix(path, "releases/")
		switch {
		case strings.HasSuffix(rest, "/run"):
			if c.deps.RunRelease == nil {
				errMsg(w, 501, "发布控制器未启用（server 未注入 release）")
				return
			}
			id, err := parseID(strings.TrimSuffix(rest, "/run"))
			if err != nil {
				errMsg(w, 400, "发布 id 无效: "+err.Error())
				return
			}
			v, err := c.deps.RunRelease(id)
			c.mutJSON(w, r, key, "releases.run", fmt.Sprintf("release=%d", id), v, err)
		case strings.HasSuffix(rest, "/abort"):
			if c.deps.AbortRelease == nil {
				errMsg(w, 501, "发布控制器未启用（server 未注入 release）")
				return
			}
			id, err := parseID(strings.TrimSuffix(rest, "/abort"))
			if err != nil {
				errMsg(w, 400, "发布 id 无效: "+err.Error())
				return
			}
			v, err := c.deps.AbortRelease(id)
			c.mutJSON(w, r, key, "releases.abort", fmt.Sprintf("release=%d", id), v, err)
		default:
			errMsg(w, 404, "未知写操作: "+path)
		}
	default:
		errMsg(w, 404, "未知写操作: "+path)
	}
}

// handleUserAction 用户子操作：/api/users/<name>/disable|/role|/password 与 DELETE /api/users/<name>。
func (c *Console) handleUserAction(w http.ResponseWriter, r *http.Request, key, rest string) {
	parts := strings.SplitN(rest, "/", 2)
	name := parts[0]
	sub := ""
	if len(parts) == 2 {
		sub = parts[1]
	}
	if name == "" {
		errMsg(w, 400, "用户名为空")
		return
	}
	switch sub {
	case "":
		if r.Method != http.MethodDelete {
			errMsg(w, 405, "仅支持 DELETE /api/users/<name>")
			return
		}
		if c.deps.DeleteUser == nil {
			errMsg(w, 501, "用户管理未启用（server 未注入 users）")
			return
		}
		err := c.deps.DeleteUser(name)
		c.mut(w, r, key, "users.delete", name, err)
	case "disable":
		if c.deps.SetUserDisabled == nil {
			errMsg(w, 501, "用户管理未启用（server 未注入 users）")
			return
		}
		var body struct {
			Disabled bool `json:"disabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {disabled}: "+err.Error())
			return
		}
		err := c.deps.SetUserDisabled(name, body.Disabled)
		c.mut(w, r, key, "users.set_disabled", fmt.Sprintf("user=%s disabled=%v", name, body.Disabled), err)
	case "role":
		if c.deps.SetUserRole == nil {
			errMsg(w, 501, "用户管理未启用（server 未注入 users）")
			return
		}
		var body struct {
			Role string `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {role}: "+err.Error())
			return
		}
		if !rbac.Valid(body.Role) {
			errMsg(w, 400, "role 应为 admin/sre/developer/viewer")
			return
		}
		err := c.deps.SetUserRole(name, body.Role)
		c.mut(w, r, key, "users.set_role", fmt.Sprintf("user=%s role=%s", name, body.Role), err)
	case "password":
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			errMsg(w, 405, "仅支持 PUT /api/users/<name>/password")
			return
		}
		if c.deps.SetUserPassword == nil {
			errMsg(w, 501, "用户管理未启用（server 未注入 users）")
			return
		}
		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			errMsg(w, 400, "body 应为 {password}: "+err.Error())
			return
		}
		err := c.deps.SetUserPassword(name, body.Password)
		c.mut(w, r, key, "users.set_password", "user="+name, err)
	default:
		errMsg(w, 404, "未知用户操作: "+rest)
	}
}

// gwKeyAuditDetail 网关 Key 审计明细（剔除 key 明文，只留脱敏尾号）。
func gwKeyAuditDetail(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return "gwkey"
	}
	if k, ok := m["key"].(string); ok {
		m["key"] = maskTail(k)
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// maskTail 脱敏（保留前 4 后 2；短串全脱敏）。
func maskTail(s string) string {
	if len(s) <= 6 {
		return strings.Repeat("•", len(s))
	}
	return s[:4] + "…" + s[len(s)-2:]
}

// userAuditDetail 用户创建审计明细（剔除 password，避免明文入审计）。
func userAuditDetail(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return "user_create"
	}
	delete(m, "password")
	b, _ := json.Marshal(m)
	return string(b)
}

// queryHours 时间窗参数（?hours=N；缺省 0=全部时间）。
func queryHours(r *http.Request) int {
	n := 0
	_, _ = fmt.Sscanf(r.URL.Query().Get("hours"), "%d", &n)
	if n < 0 || n > 24*366 {
		n = 0
	}
	return n
}

func parseID(s string) (int64, error) {
	var id int64
	if _, err := fmt.Sscanf(s, "%d", &id); err != nil {
		return 0, err
	}
	if id <= 0 {
		return 0, fmt.Errorf("id 必须为正整数")
	}
	return id, nil
}

// ok 成功响应：顶层 null → []（列表端点契约统一：空列表返回 [] 而非 null）。
func (c *Console) ok(w http.ResponseWriter, key, op string, v any, err error) {
	if err != nil {
		errMsg(w, 500, err.Error())
		return
	}
	if isNilValue(v) {
		writeJSON(w, 200, []any{})
		return
	}
	writeJSON(w, 200, v)
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map, reflect.Ptr, reflect.Interface:
		return rv.IsNil()
	}
	return false
}

func (c *Console) okText(w http.ResponseWriter, key, op string, v string, err error) {
	if err != nil {
		errMsg(w, 500, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(v))
}

func (c *Console) mut(w http.ResponseWriter, r *http.Request, key, op, detail string, err error) {
	c.Audit(key, op, detail)
	if err != nil {
		errMsg(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (c *Console) mutJSON(w http.ResponseWriter, r *http.Request, key, op, detail string, v any, err error) {
	d := detail
	if len(d) > 300 {
		d = d[:300] + "…"
	}
	c.Audit(key, op, d)
	if err != nil {
		errMsg(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, v)
}

func readAll(r *http.Request) []byte {
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 4096)
	for {
		n, err := r.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			break
		}
		if len(buf) > 1<<20 {
			break
		}
	}
	return buf
}

// page Web 控制台页（Prime 网关风格；页面定义见 page.go）。
func page(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(strings.ReplaceAll(pageHTML, "__BRAND_ICON__", BrandIconPNG)))
}
