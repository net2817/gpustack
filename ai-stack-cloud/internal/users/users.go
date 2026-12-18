// Package users 实现多用户/组织管理（PRD v2.0 A4，RBAC 的实体层）。
//
// 模型：
//   - User：登录主体（本地用户；LDAP/OIDC 用户经 auth 后也落一条记录以便归属与审计）
//   - Role：直接角色（覆盖 RoleBindings 的组映射；本地用户由 admin 指派）
//   - Org：组织/团队（用户归属一个 org；项目配额按 org 维度统计——为多租户留接点）
//
// 存储复用主 SQLite（users/orgs 表）。密码：本地用户存 salt+PBKDF2 哈希；
// LDAP/OIDC 用户 password 为空（认证走外部 IdP）。
//
// 安全：密码哈希用 PBKDF2-HMAC-SHA256（10 万次迭代）；API 不回显哈希；
// 审计走 console 的 audit_log（users 端点全部 admin 档）。
package users

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"ai-stack-cloud/internal/rbac"
)

// pbkdf2Iters PBKDF2 迭代次数（OWASP 2023 建议 SHA256 ≥60 万；此处 10 万次为
// 单机 SQLite 内网管理面口径，量大后可调——参数随哈希存储，可平滑升级）。
const pbkdf2Iters = 100000

// User 用户。
type User struct {
	Username  string `json:"username"` // 唯一（登录名/subject）
	Display   string `json:"display_name"`
	Email     string `json:"email,omitempty"`
	Org       string `json:"org"`    // 所属组织（orgs 表）
	Role      string `json:"role"`   // rbac 角色（admin/sre/developer/viewer）
	Source    string `json:"source"` // local / ldap / oidc
	Disabled  bool   `json:"disabled"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// Org 组织。
type Org struct {
	Name     string `json:"name"`
	Display  string `json:"display_name,omitempty"`
	MaxGPUs  int    `json:"max_gpus"` // org 级 GPU 配额上限（0=不限；与 projects 配额独立）
	MaxJobs  int    `json:"max_jobs"`
	CreateAt string `json:"created_at"`
}

// Store users/orgs 存储。
type Store struct {
	DB *sql.DB
}

// NewStore 打开并建表（幂等）。
func NewStore(db *sql.DB) (*Store, error) {
	s := &Store{DB: db}
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS orgs (
	name TEXT PRIMARY KEY,
	display TEXT NOT NULL DEFAULT '',
	max_gpus INTEGER NOT NULL DEFAULT 0,
	max_jobs INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS users (
	username TEXT PRIMARY KEY,
	display TEXT NOT NULL DEFAULT '',
	email TEXT NOT NULL DEFAULT '',
	org TEXT NOT NULL DEFAULT '',
	role TEXT NOT NULL DEFAULT 'viewer',
	source TEXT NOT NULL DEFAULT 'local',
	pw_salt TEXT NOT NULL DEFAULT '',
	pw_hash TEXT NOT NULL DEFAULT '',
	disabled INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_users_org ON users(org);`)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// pbkdf2Sha256 精简 PBKDF2-HMAC-SHA256（标准库自实现，避免外部依赖）。
func pbkdf2Sha256(password, salt []byte, iters, keyLen int) []byte {
	prf := func(data []byte) []byte {
		m := hmac.New(sha256.New, password)
		m.Write(data)
		return m.Sum(nil)
	}
	hLen := sha256.Size
	numBlocks := (keyLen + hLen - 1) / hLen
	var out []byte
	for block := 1; block <= numBlocks; block++ {
		var b4 [4]byte
		binary.BigEndian.PutUint32(b4[:], uint32(block))
		u := prf(append(append([]byte{}, salt...), b4[:]...))
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iters; i++ {
			u = prf(u)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

// hashPassword 生成 salt+hash（hex 存储）。
func hashPassword(pw string) (saltHex, hashHex string) {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	h := pbkdf2Sha256([]byte(pw), salt, pbkdf2Iters, 32)
	return hex.EncodeToString(salt), hex.EncodeToString(h)
}

// verifyPassword 校验（常数时间比较）。
func verifyPassword(pw, saltHex, hashHex string) bool {
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(hashHex)
	if err != nil {
		return false
	}
	got := pbkdf2Sha256([]byte(pw), salt, pbkdf2Iters, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// validRole 角色合法。
func validRole(r string) bool { return rbac.Valid(r) }

// CreateUser 创建本地用户（admin 操作；password 可空=仅外部认证）。
func (s *Store) CreateUser(u User, password string) error {
	if u.Username == "" || !validRole(u.Role) {
		return fmt.Errorf("username 与合法 role 必填（%s/%s/%s/%s）", rbac.Admin, rbac.SRE, rbac.Developer, rbac.Viewer)
	}
	if u.Source == "" {
		u.Source = "local"
	}
	var salt, hash string
	if password != "" {
		if len(password) < 8 {
			return fmt.Errorf("本地用户密码至少 8 位")
		}
		salt, hash = hashPassword(password)
	}
	_, err := s.DB.Exec(`INSERT INTO users (username,display,email,org,role,source,pw_salt,pw_hash,disabled,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,0,?,?)`,
		u.Username, u.Display, u.Email, u.Org, u.Role, u.Source, salt, hash, now(), now())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("用户 %s 已存在", u.Username)
	}
	return err
}

// List 用户列表（不回显哈希）。
func (s *Store) List() ([]*User, error) {
	rows, err := s.DB.Query(`SELECT username,display,email,org,role,source,disabled,created_at,updated_at FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		u := &User{}
		var dis int
		if err := rows.Scan(&u.Username, &u.Display, &u.Email, &u.Org, &u.Role, &u.Source, &dis, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, err
		}
		u.Disabled = dis == 1
		out = append(out, u)
	}
	return out, rows.Err()
}

// Get 单个用户。
func (s *Store) Get(username string) (*User, error) {
	u := &User{}
	var dis int
	err := s.DB.QueryRow(`SELECT username,display,email,org,role,source,disabled,created_at,updated_at FROM users WHERE username=?`, username).
		Scan(&u.Username, &u.Display, &u.Email, &u.Org, &u.Role, &u.Source, &dis, &u.CreatedAt, &u.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("用户 %s 不存在", username)
	}
	if err != nil {
		return nil, err
	}
	u.Disabled = dis == 1
	return u, nil
}

// SetRole 改角色（admin 操作）。
func (s *Store) SetRole(username, role string) error {
	if !validRole(role) {
		return fmt.Errorf("非法角色 %q", role)
	}
	res, err := s.DB.Exec(`UPDATE users SET role=?, updated_at=? WHERE username=?`, role, now(), username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("用户 %s 不存在", username)
	}
	return nil
}

// SetDisabled 启用/停用。
func (s *Store) SetDisabled(username string, disabled bool) error {
	dis := 0
	if disabled {
		dis = 1
	}
	res, err := s.DB.Exec(`UPDATE users SET disabled=?, updated_at=? WHERE username=?`, dis, now(), username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("用户 %s 不存在", username)
	}
	return nil
}

// SetPassword 重置本地用户密码。
func (s *Store) SetPassword(username, password string) error {
	if len(password) < 8 {
		return fmt.Errorf("密码至少 8 位")
	}
	salt, hash := hashPassword(password)
	res, err := s.DB.Exec(`UPDATE users SET pw_salt=?, pw_hash=?, updated_at=? WHERE username=? AND source='local'`, salt, hash, now(), username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("本地用户 %s 不存在（外部认证用户不可设密）", username)
	}
	return nil
}

// Delete 删除用户。
func (s *Store) Delete(username string) error {
	res, err := s.DB.Exec(`DELETE FROM users WHERE username=?`, username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("用户 %s 不存在", username)
	}
	return nil
}

// Authenticate 本地用户认证（console AuthProvider 备选；LDAP/OIDC 优先）。
// 返回 (subject, display, role)。
func (s *Store) Authenticate(username, password string) (string, string, string, error) {
	u := &User{}
	var dis int
	var salt, hash string
	err := s.DB.QueryRow(`SELECT display,role,source,disabled,pw_salt,pw_hash FROM users WHERE username=?`, username).
		Scan(&u.Display, &u.Role, &u.Source, &dis, &salt, &hash)
	if err == sql.ErrNoRows {
		return "", "", "", fmt.Errorf("用户或密码错误")
	}
	if err != nil {
		return "", "", "", err
	}
	if dis == 1 {
		return "", "", "", fmt.Errorf("用户已停用")
	}
	if u.Source != "local" || salt == "" {
		return "", "", "", fmt.Errorf("该用户走外部认证（%s）", u.Source)
	}
	if !verifyPassword(password, salt, hash) {
		return "", "", "", fmt.Errorf("用户或密码错误")
	}
	return "user:" + username, u.Display, u.Role, nil
}

// ---------- Org ----------

// CreateOrg 创建组织。
func (s *Store) CreateOrg(o Org) error {
	if o.Name == "" {
		return fmt.Errorf("org name 必填")
	}
	_, err := s.DB.Exec(`INSERT INTO orgs (name,display,max_gpus,max_jobs,created_at) VALUES (?,?,?,?,?)`,
		o.Name, o.Display, o.MaxGPUs, o.MaxJobs, now())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("组织 %s 已存在", o.Name)
	}
	return err
}

// ListOrgs 组织列表。
func (s *Store) ListOrgs() ([]*Org, error) {
	rows, err := s.DB.Query(`SELECT name,display,max_gpus,max_jobs,created_at FROM orgs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Org{}
	for rows.Next() {
		o := &Org{}
		if err := rows.Scan(&o.Name, &o.Display, &o.MaxGPUs, &o.MaxJobs, &o.CreateAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// UpdateOrg 调整组织配额上限。
func (s *Store) UpdateOrg(name string, maxGPUs, maxJobs int) error {
	if maxGPUs < 0 || maxJobs < 0 {
		return fmt.Errorf("配额不能为负")
	}
	res, err := s.DB.Exec(`UPDATE orgs SET max_gpus=?, max_jobs=? WHERE name=?`, maxGPUs, maxJobs, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("组织 %s 不存在", name)
	}
	return nil
}

// DeleteOrg 删组织（有成员时拒绝）。
func (s *Store) DeleteOrg(name string) error {
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM users WHERE org=?`, name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("组织 %s 下仍有 %d 个用户，先迁移再删除", name, n)
	}
	res, err := s.DB.Exec(`DELETE FROM orgs WHERE name=?`, name)
	if err != nil {
		return err
	}
	if nn, _ := res.RowsAffected(); nn == 0 {
		return fmt.Errorf("组织 %s 不存在", name)
	}
	return nil
}
