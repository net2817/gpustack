package modelctl

import (
	"path/filepath"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
)

func newVariantRepo(t *testing.T) *Repo {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := NewRepo(s.DB, filepath.Join(t.TempDir(), "pool"))
	r.Fetcher = func(source, destDir string) (int64, string, error) { return 900, "sha-v", nil }
	if _, err := r.Import(Metadata{Name: "qwen", Version: "v1", Source: "file:///tmp/qwen", ParamsB: 7, Bits: 16, CtxLen: 4096, Engine: "vllm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WaitReady("qwen", "v1", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	return r
}

// 登记变体：位宽折算（7B fp8 = 8000MB 目录名语义）+ 状态 ready + 幂等
func TestRegisterVariant(t *testing.T) {
	r := newVariantRepo(t)
	m, err := r.RegisterVariant("qwen", "v1", "fp8")
	if err != nil {
		t.Fatal(err)
	}
	if m.Bits != 8 {
		t.Fatalf("fp8 变体 Bits 应 8，得到 %d", m.Bits)
	}
	if m.Status != StatusReady {
		t.Fatalf("变体应直接 ready，得到 %s", m.Status)
	}
	// 幂等
	m2, err := r.RegisterVariant("qwen", "v1", "FP8") // 大小写归一
	if err != nil {
		t.Fatalf("幂等登记失败: %v", err)
	}
	if m2.Version != "fp8" {
		t.Fatalf("变体名应归一为 fp8，得到 %s", m2.Version)
	}
	// 列表
	vs, err := r.ListVariants("qwen", "v1")
	if err != nil || len(vs) != 1 {
		t.Fatalf("ListVariants 应 1 项: %v %v", vs, err)
	}
	if vs[0].Name != "fp8" || vs[0].Bits != 8 {
		t.Fatalf("变体信息不对: %+v", vs[0])
	}
}

// 参数一致性：手工改位宽后再登记 → 拒绝
func TestRegisterVariantConflict(t *testing.T) {
	r := newVariantRepo(t)
	if _, err := r.RegisterVariant("qwen", "v1", "fp8"); err != nil {
		t.Fatal(err)
	}
	// 模拟外部改位宽
	if _, err := r.DB.Exec(`UPDATE models SET quant='4' WHERE name='qwen' AND version='fp8'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RegisterVariant("qwen", "v1", "fp8"); err == nil {
		t.Fatal("位宽不一致的重复登记应报错")
	}
}

// 主版本必须就绪
func TestRegisterVariantBaseNotReady(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := NewRepo(s.DB, filepath.Join(t.TempDir(), "pool"))
	// Fetcher 阻塞到 release channel：保持 importing 中间态断言，且 goroutine 在测内收敛（TempDir cleanup 无竞态）
	release := make(chan struct{})
	r.Fetcher = func(source, destDir string) (int64, string, error) {
		<-release
		return 1, "s", nil
	}
	if _, err := r.Import(Metadata{Name: "q", Version: "v1", Source: "file:///x", ParamsB: 1, Bits: 16}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RegisterVariant("q", "v1", "fp8"); err == nil {
		close(release)
		t.Fatal("主模型未就绪时登记变体应报错")
	}
	close(release)
	_, _ = r.WaitReady("q", "v1", 3*time.Second)
}

// QuantizationArg 映射 + BaseVersion 主版本定位
func TestQuantizationArgAndBaseVersion(t *testing.T) {
	if QuantizationArg("awq") != "awq" || QuantizationArg("int8") != "w8a8" || QuantizationArg("fp8") != "fp8" {
		t.Fatal("QuantizationArg 映射错误")
	}
	if QuantizationArg("int4") != "" {
		t.Fatal("int4 无在线量化应返回空")
	}
	if QuantizationArg("none") != "" {
		t.Fatal("none 应返回空")
	}
	r := newVariantRepo(t)
	if _, err := r.RegisterVariant("qwen", "v1", "int8"); err != nil {
		t.Fatal(err)
	}
	bv, err := r.BaseVersion("qwen")
	if err != nil || bv != "v1" {
		t.Fatalf("BaseVersion 应 v1: %s %v", bv, err)
	}
	if !IsVariantVersion("int8") || IsVariantVersion("v1") {
		t.Fatal("IsVariantVersion 判定错误")
	}
}
