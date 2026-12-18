package console

import (
	"strings"
	"testing"
)

// bizview_test.go：业务分析/调参评测页签接线（F-B-02/F-H-01 console 面）。

// 新页签存在于 tab 栏与 views 表。
func TestBizViewTabs(t *testing.T) {
	for _, marker := range []string{
		`data-v="biz"`, `data-v="hpo"`,
		`views.biz = async function`, `views.hpo = async function`,
		`/api/v1/insight/topics`, `/api/v1/insight/feedback`,
		`/api/v1/abtests`, `/api/v1/focus/export`,
		`/api/hpo/sweeps`, `/api/evals`,
	} {
		if !strings.Contains(pageHTML, marker) {
			t.Fatalf("pageHTML 缺 %s", marker)
		}
	}
}

// 业务分析页签对非 admin 可见（biz 是业务视图不是管理面——不在 adminOnly 列表）。
func TestBizViewNotAdminOnly(t *testing.T) {
	line := adminOnlyLine(t)
	if strings.Contains(line, `biz`) {
		t.Fatal("biz 页签不应是 admin-only（业务可见）")
	}
}

func adminOnlyLine(t *testing.T) string {
	t.Helper()
	for _, l := range strings.Split(pageHTML, "\n") {
		if strings.Contains(l, "adminOnly") {
			return l
		}
	}
	t.Fatal("adminOnly 行不存在")
	return ""
}
