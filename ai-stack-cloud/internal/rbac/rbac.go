// Package rbac 实现基于角色的访问控制（PRD v2.0 A2；auth 包 Groups 是角色映射输入）。
//
// 四个内置角色（最小权限，PRD §3.3「角色最小权限、高危操作需管理员」）：
//
//	admin    管理员        —— 全部操作（含用户/配额/发布/删除类高危）
//	sre      算法/平台工程师 —— 节点/模型/LoRA/任务/发布 + 配额查看（改仍需 admin）
//	developer 业务开发      —— 任务提交/查询、用量/trace 查询、目录浏览；模型导入/删除/发布等变更不可
//	viewer   只读          —— 纯查询（GET 类）
//
// 判定模型：操作分三档 read（GET 类）/write（创建/修改）/admin（高危：删除、配额、权重热更、用户管理）。
// 会话/Key 带角色 → ServeHTTP 按路径前缀判档 → 角色不足 403。
//
// 角色来源（ Subjects → 角色）：
//   - local 模式：管理 Key 一律 admin（向后兼容，现有部署零改动）
//   - LDAP/OIDC：Groups 里匹配 RoleBindings（如 cn=pime-admin → admin）；无匹配默认 viewer
package rbac

import "strings"

// Role 内置角色。
const (
	Admin     = "admin"
	SRE       = "sre"
	Developer = "developer"
	Viewer    = "viewer"
)

// Op 操作档位。
const (
	OpRead  = "read"
	OpWrite = "write"
	OpAdmin = "admin"
)

// Level 角色权限等级（数值越高权限越大；admin=3 > sre=2 > developer=1 > viewer=0）。
var level = map[string]int{
	Admin: 3, SRE: 2, Developer: 1, Viewer: 0,
}

// Valid 合法角色名。
func Valid(role string) bool {
	_, ok := level[role]
	return ok
}

// RoleBindings 组 → 角色（LDAP/OIDC groups 匹配；大小写不敏感、子串匹配组名）。
type RoleBindings struct {
	// AdminGroups / SREGroups / DeveloperGroups 组名片段列表（如 "pime-admins"）
	AdminGroups     []string
	SREGroups       []string
	DeveloperGroups []string
}

// Resolve 按 groups 判角色（命中最高权限组；无匹配 → viewer）。
func (b *RoleBindings) Resolve(groups []string) string {
	if b == nil {
		return Viewer
	}
	best := Viewer
	for _, g := range groups {
		gl := strings.ToLower(g)
		for _, pat := range b.AdminGroups {
			if strings.Contains(gl, strings.ToLower(pat)) && level[Admin] > level[best] {
				best = Admin
			}
		}
		for _, pat := range b.SREGroups {
			if strings.Contains(gl, strings.ToLower(pat)) && level[SRE] > level[best] {
				best = SRE
			}
		}
		for _, pat := range b.DeveloperGroups {
			if strings.Contains(gl, strings.ToLower(pat)) && level[Developer] > level[best] {
				best = Developer
			}
		}
	}
	return best
}

// RequiredOp 按 console API 路径+方法判定操作档位。
// GET/HEAD 一律 read（列表/查询）；写方法按路径前缀定档。
func RequiredOp(method, path string) (string, bool) {
	if method == "GET" || method == "HEAD" {
		return OpRead, true
	}
	// 精确表（前缀 → 最高档位）
	type rule struct{ prefix, op string }
	adminRules := []rule{
		{"/api/models/", OpAdmin},      // DELETE /api/models/<n>/<v>（POST /api/models 导入是 write）
		{"/api/lora/", OpAdmin},        // DELETE
		{"/api/quota/", OpAdmin},       // PUT
		{"/api/releases", OpAdmin},     // POST run / weights / abort（GET 列表是 read，单独放行）
		{"/api/deployments/", OpAdmin}, // 扩缩/重启/删除（POST /api/deployments 创建是 write）
	}
	writeRules := []rule{
		{"/api/nodes", OpWrite},       // POST labels
		{"/api/models", OpWrite},      // POST import（DELETE 已在 admin）
		{"/api/lora", OpWrite},        // POST register
		{"/api/jobs", OpWrite},        // POST submit
		{"/api/deployments", OpWrite}, // POST 创建部署（扩缩/重启/删除已在 admin）
		{"/api/catalog/", OpWrite},    // POST /api/catalog/<name>/deploy 一键部署（GET 目录仍 read）
	}
	// POST /api/releases（创建发布单）与 run/abort/weights 是 admin
	for _, r := range adminRules {
		if strings.HasPrefix(path, r.prefix) {
			return r.op, true
		}
	}
	for _, r := range writeRules {
		if strings.HasPrefix(path, r.prefix) {
			return r.op, true
		}
	}
	return OpRead, true // 其余（usage/trace/audit/catalog/engines/jobs 列表等）均 read
}

// Allow 角色是否可执行档位。
func Allow(role, op string) bool {
	lr, ok := level[role]
	if !ok {
		return false
	}
	switch op {
	case OpRead:
		return true // 所有角色可读
	case OpWrite:
		return lr >= level[Developer]
	case OpAdmin:
		return lr >= level[SRE] // sre 及以上可执行删除/发布；配额与用户管理调用方可再收紧为 admin
	}
	return false
}

// IsStrictAdminOp 仅 admin 可操作的操作判定（配额修改、权重热更——全局资源，高危中的高危）。
func IsStrictAdminOp(method, path string) bool {
	switch {
	case method == "PUT" && strings.HasPrefix(path, "/api/quota/"):
		return true
	case method == "POST" && path == "/api/releases/weights":
		return true
	}
	return false
}
