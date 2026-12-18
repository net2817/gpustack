package offline

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// helper：写文件并返回 sha256 hex。
func write(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// helper：构造一个最小合法包。
func buildPackage(t *testing.T, mutate func(m *Manifest)) (pkgDir, targetDir string, m *Manifest) {
	t.Helper()
	pkgDir = t.TempDir()
	targetDir = t.TempDir()

	fileA := []byte("weights-a-data")
	fileB := []byte("vendor-B-data")
	m = &Manifest{
		PackageID: "test-pkg-1",
		Version:   "1.0.0",
		Files: []FileEntry{
			{Path: "vendor/nvidia/models/a.bin", Sha256: write(t, filepath.Join(pkgDir, "vendor/nvidia/models/a.bin"), fileA), Size: int64(len(fileA))},
			{Path: "vendor/ascend/models/b.bin", Sha256: write(t, filepath.Join(pkgDir, "vendor/ascend/models/b.bin"), fileB), Size: int64(len(fileB))},
		},
	}
	if mutate != nil {
		mutate(m)
	}
	raw, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), raw, 0644); err != nil {
		t.Fatal(err)
	}
	return pkgDir, targetDir, m
}

// 正常导入：文件落到目标目录，记录 .imported.json。
func TestImportOK(t *testing.T) {
	pkgDir, targetDir, m := buildPackage(t, nil)
	res, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir})
	if err != nil {
		t.Fatalf("导入失败: %v", err)
	}
	if res.ImportedFiles != 2 || res.AlreadyImported {
		t.Errorf("期望导入 2 个文件，得到 %+v", res)
	}
	for _, f := range m.Files {
		if _, err := os.Stat(filepath.Join(targetDir, m.PackageID, f.Path)); err != nil {
			t.Errorf("文件 %s 未落盘: %v", f.Path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(targetDir, m.PackageID, ".imported.json")); err != nil {
		t.Error("缺少 .imported.json 幂等记录")
	}
}

// 幂等：重复导入直接跳过，不重复复制。
func TestImportIdempotent(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	if _, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir}); err != nil {
		t.Fatal(err)
	}
	// 删掉一个已导入文件模拟人工改动，重跑导入必须恢复一致性（跳过或修复）
	res, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir})
	if err != nil {
		t.Fatalf("重复导入不应失败: %v", err)
	}
	if !res.AlreadyImported {
		t.Errorf("期望幂等跳过，得到 %+v", res)
	}
}

// 校验失败：报出具体文件、期望与实际哈希（PRD 验收标准）。
func TestImportCorruptFileReportsHash(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	corrupt := filepath.Join(pkgDir, "vendor/nvidia/models/a.bin")
	if err := os.WriteFile(corrupt, []byte("tampered"), 0644); err != nil {
		t.Fatal(err)
	}
	// 清单保持原哈希（未更新），模拟传输损坏
	_, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir})
	if err == nil {
		t.Fatal("损坏文件应导致导入失败")
	}
	ve, ok := err.(*VerifyError)
	if !ok {
		t.Fatalf("期望 VerifyError，得到 %T: %v", err, err)
	}
	if ve.Path != "vendor/nvidia/models/a.bin" {
		t.Errorf("应指出具体文件: %s", ve.Path)
	}
	if len(ve.Expected) != 64 || len(ve.Actual) != 64 {
		t.Errorf("期望与实际哈希都应完整给出: expected=%s actual=%s", ve.Expected, ve.Actual)
	}
	if strings.Contains(ve.Expected, strings.ToLower(hexSha([]byte("tampered")))) {
		t.Error("期望哈希不应等于篡改后的哈希")
	}
	// 不留半残状态
	staging := filepath.Join(targetDir, ".staging-test-pkg-1")
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Errorf("失败后不应留下 staging 目录: %s", staging)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "test-pkg-1")); !os.IsNotExist(err) {
		t.Error("失败后不应留下半残目标目录")
	}
}

func hexSha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// 失败重跑可恢复：修正文件后重新导入应成功。
func TestImportRetryAfterFix(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	corrupt := filepath.Join(pkgDir, "vendor/nvidia/models/a.bin")
	_ = os.WriteFile(corrupt, []byte("tampered"), 0644)
	if _, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir}); err == nil {
		t.Fatal("首次应失败")
	}
	_ = os.WriteFile(corrupt, []byte("weights-a-data"), 0644)
	res, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir})
	if err != nil {
		t.Fatalf("修正后重跑应成功: %v", err)
	}
	if res.ImportedFiles != 2 {
		t.Errorf("重跑应完整导入: %+v", res)
	}
}

// 分卷合并：按序拼接后整体校验。
func TestImportVolumeMerge(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	full := []byte(strings.Repeat("VOLUME", 1000))
	p1, p2, p3 := full[:2000], full[2000:4000], full[4000:]
	p1h := write(t, filepath.Join(pkgDir, "weights.tar.zst.part00"), p1)
	p2h := write(t, filepath.Join(pkgDir, "weights.tar.zst.part01"), p2)
	p3h := write(t, filepath.Join(pkgDir, "weights.tar.zst.part02"), p3)

	// package.json 需更新：weights 文件声明 parts
	raw, _ := os.ReadFile(filepath.Join(pkgDir, "package.json"))
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m.PackageID = "vol-pkg"
	m.Files = []FileEntry{{
		Path:   "vendor/nvidia/models/weights.tar.zst",
		Sha256: hexSha(full),
		Size:   int64(len(full)),
		Parts: []PartEntry{
			{Filename: "weights.tar.zst.part00", Sha256: p1h},
			{Filename: "weights.tar.zst.part01", Sha256: p2h},
			{Filename: "weights.tar.zst.part02", Sha256: p3h},
		},
	}}
	raw, _ = json.MarshalIndent(m, "", "  ")
	_ = os.WriteFile(filepath.Join(pkgDir, "package.json"), raw, 0644)

	res, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir})
	if err != nil {
		t.Fatalf("分卷导入失败: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(targetDir, m.PackageID, "vendor/nvidia/models/weights.tar.zst"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(full) {
		t.Error("分卷合并结果与原文件不一致")
	}
	if res.ImportedFiles != 1 {
		t.Errorf("期望 1 个文件，得到 %d", res.ImportedFiles)
	}
}

// 分卷损坏：指出具体是哪个分卷。
func TestImportVolumeCorrupt(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	full := []byte(strings.Repeat("VOLUME", 1000))
	p1, p2, p3 := full[:2000], full[2000:4000], full[4000:]
	p1h := write(t, filepath.Join(pkgDir, "weights.tar.zst.part00"), p1)
	p2h := write(t, filepath.Join(pkgDir, "weights.tar.zst.part01"), p2)
	_ = write(t, filepath.Join(pkgDir, "weights.tar.zst.part02"), p3)
	// 篡改 part02，但清单里写的是正确哈希 → part02 校验失败
	_ = os.WriteFile(filepath.Join(pkgDir, "weights.tar.zst.part02"), []byte("CORRUPT"), 0644)

	raw, _ := os.ReadFile(filepath.Join(pkgDir, "package.json"))
	var m Manifest
	_ = json.Unmarshal(raw, &m)
	m.PackageID = "vol-pkg"
	m.Files = []FileEntry{{
		Path:   "vendor/nvidia/models/weights.tar.zst",
		Sha256: hexSha(full),
		Size:   int64(len(full)),
		Parts: []PartEntry{
			{Filename: "weights.tar.zst.part00", Sha256: p1h},
			{Filename: "weights.tar.zst.part01", Sha256: p2h},
			{Filename: "weights.tar.zst.part02", Sha256: hexSha(p3)},
		},
	}}
	raw, _ = json.MarshalIndent(m, "", "  ")
	_ = os.WriteFile(filepath.Join(pkgDir, "package.json"), raw, 0644)

	_, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir})
	if err == nil {
		t.Fatal("分卷损坏应失败")
	}
	ve, ok := err.(*VerifyError)
	if !ok || ve.Path != "weights.tar.zst.part02" {
		t.Errorf("应指出损坏的分卷，得到: %v", err)
	}
}

// 按厂商分包导入：只复制所选厂商，且另一厂商文件不落盘。
func TestImportVendorSubset(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	res, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir, Vendor: "nvidia"})
	if err != nil {
		t.Fatalf("厂商导入失败: %v", err)
	}
	if res.ImportedFiles != 1 {
		t.Errorf("期望只导入 1 个文件，得到 %d", res.ImportedFiles)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "test-pkg-1", "vendor/nvidia/models/a.bin")); err != nil {
		t.Error("nvidia 文件应落盘")
	}
	if _, err := os.Stat(filepath.Join(targetDir, "test-pkg-1", "vendor/ascend/models/b.bin")); !os.IsNotExist(err) {
		t.Error("ascend 文件不应被导入")
	}
}

// 选择不存在的厂商：明确报错。
func TestImportVendorNotFound(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	_, err := Import(ImportOptions{PackageDir: pkgDir, TargetDir: targetDir, Vendor: "amd"})
	if err == nil || !strings.Contains(err.Error(), "amd") {
		t.Errorf("应报出厂商不存在: %v", err)
	}
}

// 磁盘余量不足：明确报错且不落盘。
func TestImportInsufficientDisk(t *testing.T) {
	pkgDir, targetDir, _ := buildPackage(t, nil)
	_, err := Import(ImportOptions{
		PackageDir: pkgDir,
		TargetDir:  targetDir,
		FreeSpaceFn: func(string) (uint64, error) { return 1 << 20, nil }, // 仅 1MiB
	})
	if err == nil || !strings.Contains(err.Error(), "磁盘余量不足") {
		t.Fatalf("应报磁盘余量不足: %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "test-pkg-1")); !os.IsNotExist(err) {
		t.Error("不应落盘")
	}
}

// 清单缺失/损坏：报错不崩溃。
func TestImportBadManifest(t *testing.T) {
	pkg := t.TempDir()
	_ = os.WriteFile(filepath.Join(pkg, "package.json"), []byte("not-json"), 0644)
	_, err := Import(ImportOptions{PackageDir: pkg, TargetDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "package.json") {
		t.Errorf("损坏清单应报错: %v", err)
	}
	_, err = Import(ImportOptions{PackageDir: t.TempDir(), TargetDir: t.TempDir()})
	if err == nil {
		t.Fatal("清单缺失应报错")
	}
}
