package users

// users_test.go：创建/认证/角色/停用/组织约束。

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"ai-stack-cloud/internal/rbac"
	_ "modernc.org/sqlite"
)

func openTmpDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "users.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(openTmpDB(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCreateAndAuthenticate(t *testing.T) {
	s := newStore(t)
	if err := s.CreateUser(User{Username: "zhang", Display: "张三", Org: "med", Role: rbac.Developer}, "password8"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sub, display, role, err := s.Authenticate("zhang", "password8")
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if sub != "user:zhang" || display != "张三" || role != rbac.Developer {
		t.Errorf("auth 结果不符: %s %s %s", sub, display, role)
	}
	// 错密码
	if _, _, _, err := s.Authenticate("zhang", "wrongpass"); err == nil {
		t.Error("错密码应拒绝")
	}
	// 短密码拒绝
	if err := s.CreateUser(User{Username: "x", Role: rbac.Viewer}, "short"); err == nil {
		t.Error("短密码应拒绝")
	}
	// 重复用户拒绝
	if err := s.CreateUser(User{Username: "zhang", Role: rbac.Viewer}, "password8"); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Errorf("重复用户应拒绝: %v", err)
	}
	// 非法角色拒绝
	if err := s.CreateUser(User{Username: "y", Role: "superman"}, "password8"); err == nil {
		t.Error("非法角色应拒绝")
	}
}

func TestDisableAndRole(t *testing.T) {
	s := newStore(t)
	_ = s.CreateUser(User{Username: "li", Display: "李", Role: rbac.SRE}, "password8")
	// 停用后认证拒绝
	if err := s.SetDisabled("li", true); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.Authenticate("li", "password8"); err == nil || !strings.Contains(err.Error(), "停用") {
		t.Errorf("停用用户应拒绝: %v", err)
	}
	// 改角色
	if err := s.SetRole("li", rbac.Admin); err != nil {
		t.Fatal(err)
	}
	u, _ := s.Get("li")
	if u.Role != rbac.Admin || !u.Disabled {
		t.Errorf("角色/停用态不符: %+v", u)
	}
	// 改回启用
	if err := s.SetDisabled("li", false); err != nil {
		t.Fatal(err)
	}
	if _, _, role, err := s.Authenticate("li", "password8"); err != nil || role != rbac.Admin {
		t.Errorf("恢复后应可登录且 admin: %v %s", err, role)
	}
	// 重置密码
	if err := s.SetPassword("li", "newpass99"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.Authenticate("li", "password8"); err == nil {
		t.Error("旧密码应失效")
	}
	if _, _, _, err := s.Authenticate("li", "newpass99"); err != nil {
		t.Errorf("新密码应可登录: %v", err)
	}
	// 删除
	if err := s.Delete("li"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("li"); err == nil {
		t.Error("删除后应查不到")
	}
}

func TestExternalUserNoPassword(t *testing.T) {
	s := newStore(t)
	// LDAP 用户：source=ldap、无密码
	if err := s.CreateUser(User{Username: "ldap-wang", Display: "王", Role: rbac.SRE, Source: "ldap"}, ""); err != nil {
		t.Fatal(err)
	}
	// 本地认证拒绝（走外部 IdP）
	if _, _, _, err := s.Authenticate("ldap-wang", ""); err == nil {
		t.Error("LDAP 用户不走本地认证")
	}
	// SetPassword 仅 local
	if err := s.SetPassword("ldap-wang", "password8"); err == nil || !strings.Contains(err.Error(), "外部认证") {
		t.Errorf("外部用户设密应拒绝: %v", err)
	}
}

func TestOrgs(t *testing.T) {
	s := newStore(t)
	if err := s.CreateOrg(Org{Name: "med", Display: "医疗线", MaxGPUs: 8, MaxJobs: 4}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateOrg(Org{Name: "med"}); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Errorf("重复 org 应拒绝: %v", err)
	}
	if err := s.UpdateOrg("med", 16, 8); err != nil {
		t.Fatal(err)
	}
	// 有成员不能删
	_ = s.CreateUser(User{Username: "zhang", Org: "med", Role: rbac.Viewer}, "password8")
	if err := s.DeleteOrg("med"); err == nil || !strings.Contains(err.Error(), "仍有") {
		t.Errorf("有成员 org 删除应拒绝: %v", err)
	}
	// 迁走后可删
	if _, err := s.DB.Exec(`DELETE FROM users WHERE username='zhang'`); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOrg("med"); err != nil {
		t.Errorf("空 org 删除应成功: %v", err)
	}
	orgs, _ := s.ListOrgs()
	if len(orgs) != 0 {
		t.Errorf("删后应空: %+v", orgs)
	}
}

func TestListAndPBKDF2Determinism(t *testing.T) {
	s := newStore(t)
	_ = s.CreateUser(User{Username: "a", Role: rbac.Viewer}, "password8")
	_ = s.CreateUser(User{Username: "b", Role: rbac.SRE, Source: "oidc"}, "")
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("列表应 2 条: %d", len(list))
	}
	if list[0].Username != "a" || list[1].Username != "b" {
		t.Errorf("排序错误: %+v", list)
	}
	// salt 随机：同密码两次哈希不同
	s1, h1 := hashPassword("password8")
	s2, h2 := hashPassword("password8")
	if s1 == s2 || h1 == h2 {
		t.Error("同密码两次哈希应不同（随机盐）")
	}
	// 但各自可验证
	if !verifyPassword("password8", s1, h1) || !verifyPassword("password8", s2, h2) {
		t.Error("哈希应可验证")
	}
}
