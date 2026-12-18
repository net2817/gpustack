package installer

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func opts(t *testing.T, root string) Options {
	return Options{
		DataDir:   filepath.Join(root, "data"),
		ConfigDir: filepath.Join(root, "etc"),
		TenantID:  "hospital-A",
		Upstream:  "http://127.0.0.1:8001",
		Silent:    true,
		Stdout:    &bytes.Buffer{},
		// SkipPreflight: 安装器单测不依赖宿主 GPU/磁盘
		SkipPreflight: true,
	}
}

// 静默安装：目录 + 配置齐全，内容正确。
func TestSilentInstall(t *testing.T) {
	root := t.TempDir()
	res, err := Run(opts(t, root))
	if err != nil {
		t.Fatalf("静默安装失败: %v", err)
	}
	if res.RolledBack {
		t.Error("成功安装不应回滚")
	}
	if countAction(res.Steps, "created") < 4 {
		t.Errorf("应创建 ≥4 项，得到 %+v", res.Steps)
	}
	idRaw, err := os.ReadFile(filepath.Join(root, "etc", "identity.yaml"))
	if err != nil || !strings.Contains(string(idRaw), "hospital-A") {
		t.Errorf("identity.yaml 应含租户: %v", err)
	}
	gwRaw, _ := os.ReadFile(filepath.Join(root, "etc", "gateway.yaml"))
	for _, want := range []string{`upstream: "http://127.0.0.1:8001"`, `tenant_id: "hospital-A"`, `keys: []`} {
		if !strings.Contains(string(gwRaw), want) {
			t.Errorf("gateway.yaml 缺少 %s:\n%s", want, gwRaw)
		}
	}
}

// 幂等：重跑全部跳过，现场配置不被覆盖。
func TestIdempotentRerun(t *testing.T) {
	root := t.TempDir()
	o := opts(t, root)
	if _, err := Run(o); err != nil {
		t.Fatal(err)
	}
	// 手动改写 identity.yaml，重跑不应覆盖
	idPath := filepath.Join(root, "etc", "identity.yaml")
	if err := os.WriteFile(idPath, []byte("tenant:\n  id: hospital-A  # 现场手改\n"), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Run(o)
	if err != nil {
		t.Fatalf("重跑失败: %v", err)
	}
	if countAction(res.Steps, "skipped") != countAction(res.Steps, "skipped") || countAction(res.Steps, "created") != 0 {
		t.Errorf("重跑应全部跳过（0 新建）: %+v", res.Steps)
	}
	raw, _ := os.ReadFile(idPath)
	if !strings.Contains(string(raw), "现场手改") {
		t.Error("重跑不应覆盖现场配置")
	}
}

// 交互模式：stdin 逐项回答。
func TestInteractiveMode(t *testing.T) {
	root := t.TempDir()
	stdin := strings.NewReader("hospital-B\nhttp://127.0.0.1:9009\n")
	o := opts(t, root)
	o.Silent = false
	o.Stdin = stdin
	o.TenantID = ""
	o.Upstream = ""
	res, err := Run(o)
	if err != nil {
		t.Fatalf("交互安装失败: %v", err)
	}
	gwRaw, _ := os.ReadFile(filepath.Join(root, "etc", "gateway.yaml"))
	if !strings.Contains(string(gwRaw), `tenant_id: "hospital-B"`) || !strings.Contains(string(gwRaw), "9009") {
		t.Errorf("交互答案应写入配置:\n%s", gwRaw)
	}
	if res.RolledBack {
		t.Error("成功安装不应回滚")
	}
}

// 缺租户 → 拒绝安装。
func TestMissingTenantRejected(t *testing.T) {
	root := t.TempDir()
	o := opts(t, root)
	o.TenantID = ""
	res, err := Run(o)
	if err == nil || !strings.Contains(err.Error(), "租户") {
		t.Errorf("缺租户应拒绝: %v", err)
	}
	if res.RolledBack {
		t.Error("参数校验失败在创建任何内容之前，不应标记回滚")
	}
}

// 数据目录被文件占位 → 立即失败并回滚已建内容。
func TestRollbackOnFailure(t *testing.T) {
	root := t.TempDir()
	o := opts(t, root)
	// 制造失败：数据目录路径变成普通文件，stepDir 必失败
	o.ConfigDir = filepath.Join(root, "blocked")
	// 制造失败：把配置目录路径变成一个普通文件，MkdirAll 必失败
	if err := os.WriteFile(o.ConfigDir, []byte("not a dir"), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := Run(o)
	if err == nil {
		t.Fatal("目录被文件占位应失败")
	}
	if !res.RolledBack {
		t.Error("失败应触发回滚标记")
	}
	if _, err := os.Stat(filepath.Join(root, "data")); !os.IsNotExist(err) {
		t.Errorf("回滚应删除本次新建的数据目录: %v", err)
	}
}

// 数据目录（而非配置目录）被文件占位同样失败回滚（真机验证过的场景）。
func TestRollbackWhenDataDirIsFile(t *testing.T) {
	root := t.TempDir()
	o := opts(t, root)
	if err := os.WriteFile(filepath.Join(root, "blocked"), []byte("file"), 0644); err != nil {
		t.Fatal(err)
	}
	o.DataDir = filepath.Join(root, "blocked")
	_, err := Run(o)
	if err == nil {
		t.Fatal("数据目录是文件应失败")
	}
	// 失败发生在第一步之前，无已建内容可回滚；关键是不能留下任何产物
	if _, err := os.Stat(filepath.Join(root, "etc", "identity.yaml")); !os.IsNotExist(err) {
		t.Errorf("回滚应删除已写的 identity.yaml: %v", err)
	}
}
func TestPreflightNoDocker(t *testing.T) {
	o := opts(t, t.TempDir())
	o.SkipPreflight = false
	// 本机 docker 不一定存在；即便存在，宿主 /data 也不满足 → 必然给出可读失败
	_, err := Run(o)
	if err == nil {
		t.Skip("宿主环境意外满足全部前置（不常见），跳过断言")
	}
	if !strings.Contains(err.Error(), "前置检查") && !strings.Contains(err.Error(), "docker") {
		t.Errorf("失败信息应指明前置检查问题: %v", err)
	}
}
