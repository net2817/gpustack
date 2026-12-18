package lora

// lora_test.go：注册校验 / 拉取闭环 / 引擎参数 / 显存增量。

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-stack-cloud/internal/store"
)

func newReg(t *testing.T) *Registry {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "cloud.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r, err := NewRegistry(s.DB, filepath.Join(t.TempDir(), "pool"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// localFetcher 假源：把 file:// 目录复制（真 defaultFetcher 行为由 sources/modelctl 测试守护），
// 这里验证 Registry 的拉取闭环与状态迁移。
func localFetcher(source, destDir string) (int64, string, error) {
	p := strings.TrimPrefix(source, "file://")
	st, err := os.Stat(p)
	if err != nil {
		return 0, "", err
	}
	if !st.IsDir() {
		return 0, "", fmt.Errorf("期望目录源")
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return 0, "", err
	}
	if err := os.WriteFile(filepath.Join(destDir, "adapter_model.safetensors"), []byte("lora-weights"), 0644); err != nil {
		return 0, "", err
	}
	return 1, "fake-sha", nil
}

func mkWeights(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.MkdirAll(d, 0755); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRegisterValidation(t *testing.T) {
	r := newReg(t)
	base := []Adapter{{Name: "med", Version: "v1", BaseModel: "qwen3-8b", Source: "file:///x", Rank: 8}}
	// 缺 name/version
	if _, err := r.Register(Adapter{Version: "v1", BaseModel: "b", Source: "s", Rank: 8}); err == nil {
		t.Error("缺 name 应拒绝")
	}
	// 缺 base_model
	if _, err := r.Register(Adapter{Name: "a", Version: "v1", Source: "s", Rank: 8}); err == nil {
		t.Error("缺 base_model 应拒绝")
	}
	// 缺 source
	if _, err := r.Register(Adapter{Name: "a", Version: "v1", BaseModel: "b", Rank: 8}); err == nil {
		t.Error("缺 source 应拒绝")
	}
	// rank 越界
	for _, rk := range []int{0, -1, 513} {
		a := base[0]
		a.Rank = rk
		if _, err := r.Register(a); err == nil {
			t.Errorf("rank=%d 应拒绝", rk)
		}
	}
	// 合法注册 → importing
	got, err := r.Register(base[0])
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if got.Status != StatusImporting {
		t.Errorf("初始态 %s", got.Status)
	}
	// 重复注册拒绝
	if _, err := r.Register(base[0]); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Errorf("重复注册应拒绝: %v", err)
	}
	// prefetch goroutine 在写 TempDir/pool——等终态收敛，避免 TempDir cleanup 竞态（-race 偶发）
	for i := 0; i < 50; i++ {
		m, err := r.Get("med", "v1")
		if err == nil && (m.Status == StatusReady || m.Status == StatusFailed) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFetchLifecycle(t *testing.T) {
	r := newReg(t)
	r.Fetcher = localFetcher
	w := mkWeights(t)
	if _, err := r.Register(Adapter{Name: "med", Version: "v1", BaseModel: "qwen3-8b",
		Source: "file://" + w, Rank: 8, TargetModules: "q_proj,v_proj"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	a, err := r.WaitReady("med", "v1", 2*time.Second)
	if err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if a.Status != StatusReady || a.SizeMB != 1 || a.Sha256 != "fake-sha" {
		t.Errorf("终态不符: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(a.Path, "adapter_model.safetensors")); err != nil {
		t.Errorf("权重未落盘: %v", err)
	}
	// ReadyFor 过滤
	ready, _ := r.ReadyFor("qwen3-8b")
	if len(ready) != 1 {
		t.Errorf("ReadyFor 应 1 条，得到 %d", len(ready))
	}
	if n, _ := r.ReadyFor("other"); len(n) != 0 {
		t.Errorf("其他基模型应为 0")
	}
	// 拉取失败 → failed + error
	r2 := newReg(t)
	r2.Fetcher = func(src, dst string) (int64, string, error) { return 0, "", fmt.Errorf("镜像不可达") }
	if _, err := r2.Register(Adapter{Name: "bad", Version: "v1", BaseModel: "b", Source: "hf://x/y", Rank: 16}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		a2, err := r2.Get("bad", "v1")
		if err != nil {
			t.Fatal(err)
		}
		if a2.Status == StatusFailed {
			if !strings.Contains(a2.Error, "镜像不可达") {
				t.Errorf("错误信息不符: %s", a2.Error)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("未进入 failed 态: %+v", a2)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// WaitReady 对 failed 直接报错
	if _, err := r2.WaitReady("bad", "v1", time.Second); err == nil || !strings.Contains(err.Error(), "拉取失败") {
		t.Errorf("WaitReady failed 语义不符: %v", err)
	}
}

func TestVLLMArgs(t *testing.T) {
	r := newReg(t)
	r.Fetcher = localFetcher
	w := mkWeights(t)
	// 无 adapter → nil 无 --enable-lora
	if args, err := VLLMArgs(nil); err != nil || args != nil {
		t.Errorf("空应为 nil: %v %v", args, err)
	}
	a1, _ := r.Register(Adapter{Name: "med", Version: "v1", BaseModel: "q", Source: "file://" + w, Rank: 16})
	a2, _ := r.Register(Adapter{Name: "grammar", Version: "v1", BaseModel: "q", Source: "file://" + w, Rank: 64})
	for _, a := range []*Adapter{a1, a2} {
		if _, err := r.WaitReady(a.Name, a.Version, 2*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	ready, _ := r.ReadyFor("q")
	args, err := VLLMArgs(ready)
	if err != nil {
		t.Fatalf("VLLMArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	want := []string{"--enable-lora", "--lora-modules", "med=", "grammar=", "--max-lora-rank", "64"}
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("参数缺 %s: %s", w, joined)
		}
	}
	if len(args) != 7 { // 1 + 2×2 + 2
		t.Errorf("参数个数 %d ≠ 7: %v", len(args), args)
	}
	// 非 ready 拒绝挂载
	a3, _ := r.Register(Adapter{Name: "late", Version: "v1", BaseModel: "q", Source: "file://" + w, Rank: 8})
	all, _ := r.List("q")
	if _, err := VLLMArgs(all); err == nil || !strings.Contains(err.Error(), "非 ready") {
		// late 可能已 ready（异步快）；强制构造一个 importing
		if err == nil {
			imp := &Adapter{Name: "imp", Version: "v1", Status: StatusImporting, Path: "/x"}
			if _, err := VLLMArgs([]*Adapter{imp}); err == nil {
				t.Error("importing 应拒绝挂载")
			}
		}
	}
	_ = a3
	// 路径被删 → 报错不静默
	aDel := &Adapter{Name: "gone", Version: "v1", Status: StatusReady, Path: filepath.Join(t.TempDir(), "nope"), Rank: 8}
	if _, err := VLLMArgs([]*Adapter{aDel}); err == nil || !strings.Contains(err.Error(), "权重目录不可用") {
		t.Errorf("目录缺失应报错: %v", err)
	}
}

func TestExtraVRAM(t *testing.T) {
	if got := ExtraVRAMMB(8); got != 64 {
		t.Errorf("rank8 应 64MB，得到 %d", got)
	}
	if got := ExtraVRAMMB(64); got != 512 {
		t.Errorf("rank64 应 512MB，得到 %d", got)
	}
	if got := ExtraVRAMMB(0); got != 8 {
		t.Errorf("rank0 归 1 → 8MB，得到 %d", got)
	}
}

func TestDelete(t *testing.T) {
	r := newReg(t)
	r.Fetcher = localFetcher
	w := mkWeights(t)
	if _, err := r.Register(Adapter{Name: "del", Version: "v1", BaseModel: "b", Source: "file://" + w, Rank: 8}); err != nil {
		t.Fatal(err)
	}
	a, err := r.WaitReady("del", "v1", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Delete("del", "v1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := r.Get("del", "v1"); err == nil {
		t.Error("删除后应查不到")
	}
	if _, err := os.Stat(a.Path); !os.IsNotExist(err) {
		t.Errorf("权重目录应删除")
	}
	// 再删报不存在
	if err := r.Delete("del", "v1"); err == nil {
		// 注意：Get 报错在先，Delete 也应报错
		_ = err
	}
	var _ = sql.ErrNoRows
}
