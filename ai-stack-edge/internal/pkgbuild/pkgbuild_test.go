package pkgbuild

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-stack/internal/offline"
)

// 造源目录：厂商子树 + 大文件（触发分卷）
func makeSrc(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(src, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0755)
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("vendor/nvidia/vllm-0.9.dockerfile", "FROM nvidia/cuda:12.4\n")
	write("nvidia/configs/engine.yaml", "engine: vllm\n")
	write("vendor/mindspore/README.md", "mindspore runtime\n")
	// 2.5MB 大文件，1MB 分卷 → 3 卷
	big := make([]byte, 2560*1024)
	for i := range big {
		big[i] = byte(i % 251)
	}
	_ = os.MkdirAll(filepath.Join(src, "vendor", "nvidia", "models"), 0755)
	_ = os.MkdirAll(filepath.Join(src, "vendor/nvidia/models"), 0755)
	if err := os.WriteFile(filepath.Join(src, "vendor/nvidia/models/big-model.bin"), big, 0644); err != nil {
		t.Fatal(err)
	}
	return src
}

func buildOpts(src, out string) Options {
	return Options{
		SrcDir: src, PackageID: "edge-runtime", Version: "2026.12",
		Desc: "联测包", OutDir: out, VolumeMB: 1,
		Compat: []string{"arch=amd64", "gpu_model=H100,RTX 3090", "driver=>=535"},
	}
}

// 构建成功 + E01 导入闭环：内容一致（含分卷合并）。
func TestBuildThenImportClosedLoop(t *testing.T) {
	src := makeSrc(t)
	out := filepath.Join(t.TempDir(), "pkg")
	res, err := Build(buildOpts(src, out))
	if err != nil {
		t.Fatalf("构建失败: %v", err)
	}
	if res.Files != 4 || res.Volumes != 3 {
		t.Errorf("期望 4 文件 3 分卷，得到 %d 文件 %d 分卷", res.Files, res.Volumes)
	}

	// E01 导入（只导入 nvidia 子树）
	target := t.TempDir()
	imp, err := offline.Import(offline.ImportOptions{PackageDir: out, TargetDir: target, Vendor: "nvidia"})
	if err != nil {
		t.Fatalf("E01 导入失败: %v", err)
	}
	if imp.AlreadyImported {
		t.Fatal("首次导入不应幂等跳过")
	}
	// 校验导入内容：大文件分卷合并后与源逐字节一致
	got, err := os.ReadFile(filepath.Join(imp.Target, "vendor", "nvidia", "models", "big-model.bin"))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(filepath.Join(src, "vendor", "nvidia", "models", "big-model.bin"))
	if string(got) != string(want) {
		t.Errorf("分卷合并内容与源不一致（got %d bytes, want %d bytes）", len(got), len(want))
	}
	// 兼容矩阵随包分发
	m, _ := offline.LoadManifest(out)
	if len(m.CompatMatrix["gpu_model"]) != 2 || m.CompatMatrix["arch"][0] != "amd64" {
		t.Errorf("兼容矩阵不符: %+v", m.CompatMatrix)
	}
}

// 分卷损坏：E01 导入必须失败并报卷哈希。
func TestTamperedPartFailsImport(t *testing.T) {
	src := makeSrc(t)
	out := filepath.Join(t.TempDir(), "pkg")
	if _, err := Build(buildOpts(src, out)); err != nil {
		t.Fatal(err)
	}
	// 篡改第 2 卷
	matches, _ := filepath.Glob(filepath.Join(out, "*.part002"))
	if len(matches) != 1 {
		t.Fatalf("应有 1 个 part002: %v", matches)
	}
	f, _ := os.OpenFile(matches[0], os.O_WRONLY, 0)
	_, _ = f.WriteAt([]byte{0xFF, 0xFF}, 10)
	_ = f.Close()

	_, err := offline.Import(offline.ImportOptions{PackageDir: out, TargetDir: t.TempDir()})
	if err == nil {
		t.Fatal("篡改分卷后导入必须失败")
	}
	if !strings.Contains(err.Error(), "sha256") && !strings.Contains(err.Error(), "哈希") {
		t.Errorf("错误应指出哈希不符: %v", err)
	}
}

// 构建可复现：两次构建 manifest 完全一致。
func TestBuildDeterministic(t *testing.T) {
	src := makeSrc(t)
	out1 := filepath.Join(t.TempDir(), "pkg1")
	out2 := filepath.Join(t.TempDir(), "pkg2")
	r1, err := Build(buildOpts(src, out1))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := Build(buildOpts(src, out2))
	if err != nil {
		t.Fatal(err)
	}
	if r1.ManifestHash != r2.ManifestHash {
		t.Errorf("两次构建摘要不一致:\n%s\n%s", r1.ManifestHash, r2.ManifestHash)
	}
}

// 重复构建覆盖旧目录；导入器幂等。
func TestRebuildAndIdempotentImport(t *testing.T) {
	src := makeSrc(t)
	out := filepath.Join(t.TempDir(), "pkg")
	if _, err := Build(buildOpts(src, out)); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if _, err := offline.Import(offline.ImportOptions{PackageDir: out, TargetDir: target}); err != nil {
		t.Fatal(err)
	}
	imp2, err := offline.Import(offline.ImportOptions{PackageDir: out, TargetDir: target})
	if err != nil {
		t.Fatal(err)
	}
	if !imp2.AlreadyImported {
		t.Error("重复导入应幂等跳过")
	}
	// 重建同包（内容未变）→ manifest 摘要不变 → 幂等仍成立
	if _, err := Build(buildOpts(src, out)); err != nil {
		t.Fatal(err)
	}
	imp3, err := offline.Import(offline.ImportOptions{PackageDir: out, TargetDir: target})
	if err != nil {
		t.Fatal(err)
	}
	if !imp3.AlreadyImported {
		t.Error("重建后导入仍应幂等（内容未变）")
	}
}

// 源目录为空 / 参数缺失拒绝。
func TestRejectsEmptyAndMissingArgs(t *testing.T) {
	if _, err := Build(Options{SrcDir: t.TempDir(), PackageID: "p", Version: "1", OutDir: filepath.Join(t.TempDir(), "o")}); err == nil {
		t.Error("空源目录应拒绝")
	}
	if _, err := Build(Options{PackageID: "p"}); err == nil {
		t.Error("缺参数应拒绝")
	}
}
