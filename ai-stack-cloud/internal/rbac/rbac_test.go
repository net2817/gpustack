package rbac

// rbac_test.go：档位判定 / 角色放行 / Groups 解析。

import "testing"

func TestRequiredOp(t *testing.T) {
	cases := []struct {
		method, path, op string
	}{
		{"GET", "/api/nodes", OpRead},
		{"POST", "/api/nodes/abc/labels", OpWrite},
		{"POST", "/api/models", OpWrite},
		{"DELETE", "/api/models/qwen/v1", OpAdmin},
		{"POST", "/api/lora", OpWrite},
		{"DELETE", "/api/lora/med/v1", OpAdmin},
		{"GET", "/api/quota", OpRead},
		{"PUT", "/api/quota/p1", OpAdmin},
		{"POST", "/api/releases", OpAdmin},
		{"POST", "/api/releases/3", OpAdmin},
		{"POST", "/api/releases/weights", OpAdmin},
		{"POST", "/api/jobs", OpWrite},
		{"GET", "/api/usage/project", OpRead},
		{"GET", "/api/v1/trace", OpRead},
		{"GET", "/api/audit", OpRead},
		{"GET", "/api/catalog", OpRead},
		{"GET", "/api/engines", OpRead},
	}
	for _, c := range cases {
		op, ok := RequiredOp(c.method, c.path)
		if !ok {
			t.Errorf("%s %s 未识别", c.method, c.path)
		}
		if op != c.op {
			t.Errorf("%s %s: 期望 %s 得到 %s", c.method, c.path, c.op, op)
		}
	}
}

func TestAllow(t *testing.T) {
	cases := []struct {
		role, op string
		allow    bool
	}{
		{Admin, OpAdmin, true},
		{Admin, OpWrite, true},
		{SRE, OpAdmin, true}, // sre 可删除/发布
		{SRE, OpWrite, true},
		{Developer, OpWrite, true},
		{Developer, OpAdmin, false},
		{Viewer, OpRead, true},
		{Viewer, OpWrite, false},
		{Viewer, OpAdmin, false},
		{"unknown", OpRead, false},
	}
	for _, c := range cases {
		if got := Allow(c.role, c.op); got != c.allow {
			t.Errorf("%s × %s: 期望 %v 得到 %v", c.role, c.op, c.allow, got)
		}
	}
}

func TestResolveGroups(t *testing.T) {
	b := &RoleBindings{
		AdminGroups:     []string{"pime-admins"},
		SREGroups:       []string{"pime-sre", "platform-eng"},
		DeveloperGroups: []string{"biz-dev"},
	}
	cases := []struct {
		groups []string
		want   string
	}{
		{[]string{"cn=pime-admins,ou=groups"}, Admin},
		{[]string{"pime-sre"}, SRE},
		{[]string{"PLATFORM-ENG"}, SRE}, // 大小写不敏感
		{[]string{"biz-dev-hz"}, Developer},
		{[]string{"other"}, Viewer},
		{nil, Viewer},
		// 多组命中最高权限
		{[]string{"biz-dev", "pime-admins"}, Admin},
	}
	for _, c := range cases {
		if got := b.Resolve(c.groups); got != c.want {
			t.Errorf("%v: 期望 %s 得到 %s", c.groups, c.want, got)
		}
	}
	// nil bindings → 全 viewer
	if got := (*RoleBindings)(nil).Resolve([]string{"pime-admins"}); got != Viewer {
		t.Errorf("nil bindings 应 viewer，得到 %s", got)
	}
}

func TestStrictAdminOp(t *testing.T) {
	if !IsStrictAdminOp("PUT", "/api/quota/p1") || !IsStrictAdminOp("POST", "/api/releases/weights") {
		t.Error("配额 PUT 与权重热更应为 StrictAdmin")
	}
	if IsStrictAdminOp("GET", "/api/quota") || IsStrictAdminOp("PUT", "/api/models/x") {
		t.Error("其它操作不应为 StrictAdmin")
	}
}
