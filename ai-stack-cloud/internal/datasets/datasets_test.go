package datasets

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// datasets_test.go：F-T-04 验收——注册版本化、多任务引用、产物血缘、删除保护。

func newStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "ds.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// 注册：命名校验、scheme 校验、重复拒绝、Get 回读。
func TestRegister(t *testing.T) {
	s := newStore(t)
	d, err := s.Register("med-qa", "v2026.12", "file:///data/datasets/med-qa", 12000, 512, "abc123", `{"domain":"医疗"}`)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != "ready" || d.Rows != 12000 {
		t.Fatalf("注册字段错: %+v", d)
	}
	if d.ID() != "med-qa@v2026.12" {
		t.Fatalf("id 错: %s", d.ID())
	}
	// 重复拒绝
	if _, err := s.Register("med-qa", "v2026.12", "file:///x", 0, 0, "", ""); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("重复注册应拒绝: %v", err)
	}
	// 非法命名
	if _, err := s.Register("Med QA", "v1", "file:///x", 0, 0, "", ""); err == nil {
		t.Fatal("大写+空格命名应拒绝")
	}
	// 无 scheme
	if _, err := s.Register("ok-name", "v1", "/local/path", 0, 0, "", ""); err == nil {
		t.Fatal("source 无 scheme 应拒绝")
	}
	// Get 回读
	g, err := s.Get("med-qa", "v2026.12")
	if err != nil {
		t.Fatal(err)
	}
	if g.Sha256 != "abc123" || !strings.Contains(g.TagsJSON, "医疗") {
		t.Fatalf("回读错: %+v", g)
	}
	// 不存在
	if _, err := s.Get("nope", "v1"); err == nil {
		t.Fatal("不存在应报错")
	}
}

// 引用：多任务引用 + 删除保护（被引用拒绝，解除后可删）。
func TestRefsAndDeleteProtection(t *testing.T) {
	s := newStore(t)
	if _, err := s.Register("ds-a", "v1", "file:///a", 10, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	// 引用不存在数据集拒绝
	if err := s.AddRef("ghost", "v1", "job-1"); err == nil {
		t.Fatal("引用不存在数据集应拒绝")
	}
	// 两个任务引用
	if err := s.AddRef("ds-a", "v1", "job-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRef("ds-a", "v1", "job-2"); err != nil {
		t.Fatal(err)
	}
	refs, err := s.RefsOf("ds-a", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 || refs[0] != "job-1" {
		t.Fatalf("引用列表错: %v", refs)
	}
	// 删除保护
	if err := s.Delete("ds-a", "v1"); err == nil || !strings.Contains(err.Error(), "血缘保护") {
		t.Fatalf("被引用删除应拒绝: %v", err)
	}
	// 解除引用（模拟任务结束清理）——直接删 refs 行（调用方语义）
	if _, err := s.DB.Exec(`DELETE FROM dataset_refs WHERE dataset_id='ds-a@v1'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("ds-a", "v1"); err != nil {
		t.Fatalf("解除引用后应可删: %v", err)
	}
	if _, err := s.Get("ds-a", "v1"); err == nil {
		t.Fatal("删除后 Get 应报错")
	}
}

// 产物登记：adapter/checkpoint + 血缘回指数据集；数据集不存在时软置空。
func TestArtifacts(t *testing.T) {
	s := newStore(t)
	if _, err := s.Register("train-ds", "v2", "s3://bucket/ds", 5000, 100, "", ""); err != nil {
		t.Fatal(err)
	}
	a1, err := s.RegisterArtifact("adapter", "med-lora-r16", "job-9", "train-ds@v2", "qwen@v1")
	if err != nil {
		t.Fatal(err)
	}
	if a1.DatasetRef != "train-ds@v2" {
		t.Fatalf("血缘回指错: %+v", a1)
	}
	// 不存在数据集 → 软置空（血缘以 job_id 为主回溯）
	a2, err := s.RegisterArtifact("checkpoint", "ckpt-100", "job-9", "ghost@v1", "qwen@v1")
	if err != nil {
		t.Fatal(err)
	}
	if a2.DatasetRef != "" {
		t.Fatalf("不存在数据集应软置空: %+v", a2)
	}
	// 非法 kind
	if _, err := s.RegisterArtifact("model", "x", "job-1", "", ""); err == nil {
		t.Fatal("非法 kind 应拒绝")
	}
	// 血缘正向查询
	arts, err := s.ArtifactsOf("train-ds", "v2")
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 1 || arts[0].Name != "med-lora-r16" {
		t.Fatalf("血缘查询错: %+v", arts)
	}
}

// List 倒序（updated_at desc）。
func TestList(t *testing.T) {
	s := newStore(t)
	if _, err := s.Register("ds-1", "v1", "file:///1", 0, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Register("ds-2", "v1", "file:///2", 0, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "ds-2" {
		t.Fatalf("List 倒序错: %+v", list)
	}
}
