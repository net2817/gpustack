package jobs

import (
	"testing"
)

// reconcile_test.go：F-T-02 真机收口——k8s 形态任务终态回写（ReconcileDone）。

func newMgr(t *testing.T) *Manager {
	t.Helper()
	m, _ := setup(t)
	return m
}

// running train 任务探测到 Succeeded → done；unknown 跳过。
func TestReconcileDone(t *testing.T) {
	m := newMgr(t)
	for _, id := range []string{"j1", "j2", "j3"} {
		if _, err := m.DB.Exec(`INSERT INTO jobs (id, kind, project, name, yaml, status, submitted_at, updated_at) VALUES (?, 'train', 'p', ?, '', 'running', datetime('now'), datetime('now'))`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	probe := func(id string) (bool, bool) {
		switch id {
		case "j1":
			return true, true
		case "j2":
			return false, false // 探测不到（Pod 被清）——跳过不误杀
		default:
			return false, true // j3 仍在跑（known 且未成功——不动）
		}
	}
	closed := m.ReconcileDone(probe)
	if len(closed) != 1 || closed[0] != "j1" {
		t.Fatalf("应只收尾 j1: %v", closed)
	}
	var st string
	_ = m.DB.QueryRow(`SELECT status FROM jobs WHERE id='j1'`).Scan(&st)
	if st != "done" {
		t.Fatalf("j1 应 done: %s", st)
	}
	_ = m.DB.QueryRow(`SELECT status FROM jobs WHERE id='j2'`).Scan(&st)
	if st != "running" {
		t.Fatalf("j2 unknown 应保持 running: %s", st)
	}
}

// live 外的任务（重启后）：Complete 直接收尾 DB。
func TestCompleteAfterRestart(t *testing.T) {
	m := newMgr(t)
	if _, err := m.DB.Exec(`INSERT INTO jobs (id, kind, project, name, yaml, status, submitted_at, updated_at) VALUES ('jx', 'train', 'p', 'jx', '', 'running', datetime('now'), datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	if err := m.Complete("jx", true); err != nil {
		t.Fatal(err)
	}
	var st string
	_ = m.DB.QueryRow(`SELECT status FROM jobs WHERE id='jx'`).Scan(&st)
	if st != "done" {
		t.Fatalf("重启后 Complete 应收尾 DB: %s", st)
	}
}
