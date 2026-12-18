// Package offline 实现离线包的导入（PRD F-E01）。
//
// 规则：
//  1. 逐文件 sha256 校验，任一不符立即中止，并报出具体文件、期望与实际哈希
//  2. 分卷自动合并：file 可声明 parts，导入时按序拼接并校验整体哈希
//  3. 按厂商分包导入：只复制所选厂商子树，导入前检查磁盘余量，不占满磁盘
//  4. 幂等：先写 staging 再原子改名；重复导入同一包直接跳过；失败不留半残状态
package offline

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// FileEntry 包内文件清单项。
type FileEntry struct {
	Path   string       `json:"path"`             // 包内相对路径
	Sha256 string       `json:"sha256"`           // 期望哈希（hex）
	Size   int64        `json:"size"`             // 字节数
	Parts  []PartEntry  `json:"parts,omitempty"`  // 分卷文件（按序拼接）
}

// PartEntry 分卷文件项。
type PartEntry struct {
	Filename string `json:"filename"` // 分卷文件名（位于包根目录）
	Sha256   string `json:"sha256"`   // 分卷自身哈希
}

// Manifest 离线包清单（与云端构建器 F-C12 共用同一 schema）。
type Manifest struct {
	PackageID   string      `json:"package_id"`
	Version     string      `json:"version"`
	Description string      `json:"description,omitempty"`
	Files       []FileEntry `json:"files"`
	// CompatMatrix 兼容矩阵（卡型/驱动/引擎版本），原样随包分发。
	CompatMatrix map[string][]string `json:"compat_matrix,omitempty"`
}

// Digest 返回清单的规范化摘要，用于幂等判断。
func (m *Manifest) Digest() string {
	b, _ := json.Marshal(struct {
		PackageID string              `json:"package_id"`
		Version   string              `json:"version"`
		Files     []FileEntry         `json:"files"`
		Compat    map[string][]string `json:"compat_matrix,omitempty"`
	}{m.PackageID, m.Version, m.Files, m.CompatMatrix})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ImportOptions 导入参数。
type ImportOptions struct {
	PackageDir string // U 盘上的包目录（含 package.json）
	TargetDir  string // 本机存储根目录（导入后为 <TargetDir>/<PackageID>）
	Vendor     string // 只导入指定厂商子树；空表示全部
	// FreeSpaceFn 查询目标目录所在盘的剩余字节；测试可注入。nil 时用 statfs。
	FreeSpaceFn func(dir string) (uint64, error)
	// MinFreeMargin 导入所需额外余量（字节）。默认 512MiB。
	MinFreeMargin uint64
	Now           func() time.Time // 幂等记录用时间；测试可注入
}

// Result 导入结果。
type Result struct {
	AlreadyImported bool
	ImportedFiles   int
	Vendor          string
	Target          string
}

// VerifyError 单文件校验失败（验收：报出具体文件、期望与实际哈希）。
type VerifyError struct {
	Path     string
	Expected string
	Actual   string
}

func (e *VerifyError) Error() string {
	return fmt.Sprintf("文件校验失败: %s\n  期望 sha256: %s\n  实际 sha256: %s\n请重新拷贝该文件后重试", e.Path, e.Expected, e.Actual)
}

// sha256File 计算文件哈希。
func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// LoadManifest 读取并解析包清单。
func LoadManifest(packageDir string) (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(packageDir, "package.json"))
	if err != nil {
		return nil, fmt.Errorf("读取 package.json 失败: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("package.json 解析失败: %w", err)
	}
	if m.PackageID == "" || len(m.Files) == 0 {
		return nil, fmt.Errorf("package.json 缺少 package_id 或 files")
	}
	return &m, nil
}

// manifestPath 判断文件是否属于某厂商子树。vendor 为空表示全部。
func manifestPath(path, vendor string) bool {
	if vendor == "" {
		return true
	}
	return strings.HasPrefix(path, "vendor/"+vendor+"/")
}

// freeSpace 默认磁盘余量查询。
func freeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// Import 执行导入。整体流程见包注释；任何失败都不在目标目录留下半残状态。
func Import(opts ImportOptions) (res *Result, retErr error) {
	m, err := LoadManifest(opts.PackageDir)
	if err != nil {
		return nil, err
	}
	target := filepath.Join(opts.TargetDir, m.PackageID)

	// 幂等：已导入且清单一致则跳过
	if rec, err := os.ReadFile(filepath.Join(target, ".imported.json")); err == nil {
		var prev struct {
			ManifestHash string `json:"manifest_hash"`
		}
		if json.Unmarshal(rec, &prev) == nil && prev.ManifestHash == m.Digest() {
			return &Result{AlreadyImported: true, Target: target, Vendor: opts.Vendor}, nil
		}
	}

	// 选中文件（按厂商过滤），清单顺序稳定化便于复现
	var selected []FileEntry
	totalBytes := int64(0)
	for _, f := range m.Files {
		if manifestPath(f.Path, opts.Vendor) {
			selected = append(selected, f)
			totalBytes += f.Size
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("包内没有厂商 %q 的文件；可用厂商见 package.json 的 files 路径前缀", opts.Vendor)
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Path < selected[j].Path })

	// 磁盘余量检查（不占满磁盘）：文件总量 + 安全余量
	margin := opts.MinFreeMargin
	if margin == 0 {
		margin = 512 << 20
	}
	fsFn := opts.FreeSpaceFn
	if fsFn == nil {
		fsFn = freeSpace
	}
	if err := os.MkdirAll(opts.TargetDir, 0755); err != nil {
		return nil, err
	}
	free, err := fsFn(opts.TargetDir)
	if err != nil {
		return nil, fmt.Errorf("查询磁盘余量失败: %w", err)
	}
	if free < uint64(totalBytes)+margin {
		return nil, fmt.Errorf("磁盘余量不足：需要 %d MiB（含 %d MiB 安全余量），仅剩 %d MiB；请清理后重试或分厂商导入",
			(totalBytes+int64(margin))>>20, margin>>20, free>>20)
	}

	// staging：先全部落到临时目录，全部校验通过后原子改名
	staging := filepath.Join(opts.TargetDir, ".staging-"+m.PackageID)
	_ = os.RemoveAll(staging) // 清理上次失败残留
	if err := os.MkdirAll(staging, 0755); err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = os.RemoveAll(staging) // 失败即清理，不留半残状态
		}
	}()

	for _, f := range selected {
		dst := filepath.Join(staging, f.Path)
		if err2 := os.MkdirAll(filepath.Dir(dst), 0755); err2 != nil {
			return nil, err2
		}
		if len(f.Parts) > 0 {
			if err2 := mergeParts(opts.PackageDir, f, dst); err2 != nil {
				return nil, err2
			}
		} else {
			src := filepath.Join(opts.PackageDir, f.Path)
			if err2 := copyFile(src, dst); err2 != nil {
				return nil, fmt.Errorf("复制 %s 失败: %w", f.Path, err2)
			}
		}
		// 逐文件校验，任一不符中止
		got, size, err2 := sha256File(dst)
		if err2 != nil {
			return nil, err2
		}
		if got != strings.ToLower(f.Sha256) {
			return nil, &VerifyError{Path: f.Path, Expected: strings.ToLower(f.Sha256), Actual: got}
		}
		if f.Size != 0 && size != f.Size {
			return nil, fmt.Errorf("文件大小不符: %s 期望 %d 实际 %d", f.Path, f.Size, size)
		}
	}

	// 幂等记录：清单原文 + 导入时间
	if err2 := writeImportedRecord(staging, m, opts, fileCount(selected)); err2 != nil {
		return nil, err2
	}

	// 原子改名：staging → <TargetDir>/<PackageID>
	_ = os.RemoveAll(target)
	if err2 := os.Rename(staging, target); err2 != nil {
		return nil, err2
	}
	return &Result{ImportedFiles: len(selected), Vendor: opts.Vendor, Target: target}, nil
}

func fileCount(entries []FileEntry) int { return len(entries) }

func writeImportedRecord(dir string, m *Manifest, opts ImportOptions, n int) error {
	now := time.Now()
	if opts.Now != nil {
		now = opts.Now()
	}
	rec := map[string]any{
		"package_id":    m.PackageID,
		"version":       m.Version,
		"manifest_hash": m.Digest(),
		"imported_at":   now.UTC().Format(time.RFC3339),
		"files":         n,
		"vendor":        opts.Vendor,
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	return os.WriteFile(filepath.Join(dir, ".imported.json"), b, 0644)
}

// mergeParts 按清单顺序拼接分卷，先逐卷校验再拼接，最后整体哈希在调用方校验。
func mergeParts(packageDir string, f FileEntry, dst string) error {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	for _, p := range f.Parts {
		src := filepath.Join(packageDir, p.Filename)
		got, _, err := sha256File(src)
		if err != nil {
			return fmt.Errorf("分卷 %s 读取失败: %w", p.Filename, err)
		}
		if got != strings.ToLower(p.Sha256) {
			return &VerifyError{Path: p.Filename, Expected: strings.ToLower(p.Sha256), Actual: got}
		}
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		_ = in.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	_, err = io.Copy(out, in)
	return err
}
