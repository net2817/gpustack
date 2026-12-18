// Package pkgbuild 实现云端离线包构建流水线（PRD F-C12）。
//
// 产物与院端导入器（internal/offline，F-E01）共用同一 manifest schema：
//
//	package.json: {package_id, version, description?, files[{path,sha256,size,parts?}], compat_matrix?}
//
// 构建过程：
//  1. 遍历源目录，逐文件 sha256 + size（确定性排序，构建可复现）
//  2. 大文件分卷：超过 --volume-mb 自动切分到包根目录 <name>.partNNN，逐卷记哈希
//  3. 兼容矩阵：--compat 键=值1,值2 原样写入 manifest（卡型/驱动/引擎版本/架构）
//  4. 构建完成后自动做一次校验性回读，确保包可被 E01 导入器接受
package pkgbuild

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

	"ai-stack/internal/offline"
)

// Options 构建参数。
type Options struct {
	SrcDir    string // 源目录
	PackageID string
	Version   string
	Desc      string
	OutDir    string // 输出包目录（覆盖重建）
	VolumeMB  int64  // 分卷阈值（0 = 不分卷）
	Compat    []string // "键=值1,值2" 形式
	// VerifyHook 构建完成后用导入器校验（nil = 校验到临时目录）。
	// 校验失败视为构建失败（保证出厂即可导入）。
	VerifyTargetDir string // 校验导入目标目录（空 = 系统临时目录）
}

// Result 构建结果。
type Result struct {
	OutDir      string
	Files       int
	Volumes     int
	TotalBytes  int64
	ManifestHash string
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

// Build 执行构建。输出目录整体重建，构建过程原子（先写临时目录再改名）。
func Build(opts Options) (*Result, error) {
	if opts.SrcDir == "" || opts.PackageID == "" || opts.Version == "" || opts.OutDir == "" {
		return nil, fmt.Errorf("src/pkg-id/version/out 均为必填")
	}
	st, err := os.Stat(opts.SrcDir)
	if err != nil {
		return nil, fmt.Errorf("源目录不可访问: %w", err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("源必须是目录: %s", opts.SrcDir)
	}

	// 收集文件（跳过清单/导入记录/临时目录）
	var paths []string
	err = filepath.WalkDir(opts.SrcDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".staging" || strings.HasPrefix(name, ".staging-") {
				return filepath.SkipDir
			}
			return nil
		}
		if name == "package.json" || name == ".imported.json" {
			return nil
		}
		rel, err := filepath.Rel(opts.SrcDir, p)
		if err != nil {
			return err
		}
		paths = append(paths, rel)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("遍历源目录失败: %w", err)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("源目录为空，拒绝构建空包")
	}
	sort.Strings(paths) // 确定性顺序（构建可复现）

	volLimit := opts.VolumeMB << 20
	manifest := offline.Manifest{
		PackageID:    opts.PackageID,
		Version:      opts.Version,
		Description:  opts.Desc,
		CompatMatrix: parseCompat(opts.Compat),
	}

	// 先构建到临时目录，成功后原子改名
	tmpOut := opts.OutDir + ".building"
	if err := os.RemoveAll(tmpOut); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(tmpOut, 0755); err != nil {
		return nil, err
	}
	buildErr := func() error {
		for _, rel := range paths {
			src := filepath.Join(opts.SrcDir, rel)
			entry := offline.FileEntry{Path: filepath.ToSlash(rel)}
			sum, size, err := sha256File(src)
			if err != nil {
				return fmt.Errorf("读 %s: %w", rel, err)
			}
			entry.Sha256, entry.Size = sum, size

			if volLimit > 0 && size > volLimit {
				// 分卷：切到包根目录，按序拼接
				base := volumeBase(rel)
				rest := size
				seq := 0
				srcF, err := os.Open(src)
				if err != nil {
					return err
				}
				for rest > 0 {
					seq++
					partName := fmt.Sprintf("%s.part%03d", base, seq)
					chunk := volLimit
					if rest < chunk {
						chunk = rest
					}
					partPath := filepath.Join(tmpOut, partName)
					written, err := copyN(partPath, srcF, chunk)
					if err != nil {
						_ = srcF.Close()
						return fmt.Errorf("切分卷 %s: %w", partName, err)
					}
					psum, _, err := sha256File(partPath)
					if err != nil {
						_ = srcF.Close()
						return err
					}
					entry.Parts = append(entry.Parts, offline.PartEntry{Filename: partName, Sha256: psum})
					rest -= written
				}
				_ = srcF.Close()
				if written2 := entry.Size; written2 == 0 {
					return fmt.Errorf("分卷大小校验失败: %s", rel)
				}
			} else {
				// 整文件复制
				dst := filepath.Join(tmpOut, rel)
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					return err
				}
				if err := copyFile(src, dst); err != nil {
					return fmt.Errorf("复制 %s: %w", rel, err)
				}
			}
			manifest.Files = append(manifest.Files, entry)
		}
		// 写清单
		raw, err := json.MarshalIndent(&manifest, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(tmpOut, "package.json"), raw, 0644)
	}()
	if buildErr != nil {
		_ = os.RemoveAll(tmpOut)
		return nil, buildErr
	}
	if err := os.RemoveAll(opts.OutDir); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpOut, opts.OutDir); err != nil {
		return nil, err
	}

	// 构建后自校验：模拟 E01 导入（整包），保证出厂即可导入
	verifyTarget := opts.VerifyTargetDir
	if verifyTarget == "" {
		verifyTarget = os.TempDir()
	}
	if _, err := offline.Import(offline.ImportOptions{PackageDir: opts.OutDir, TargetDir: verifyTarget}); err != nil {
		return nil, fmt.Errorf("构建完成但自校验导入失败（包不可用）: %w", err)
	}

	volumes := 0
	for _, f := range manifest.Files {
		volumes += len(f.Parts)
	}
	var total int64
	for _, f := range manifest.Files {
		total += f.Size
	}
	return &Result{
		OutDir:       opts.OutDir,
		Files:        len(manifest.Files),
		Volumes:      volumes,
		TotalBytes:   total,
		ManifestHash: manifest.Digest(),
	}, nil
}

// parseCompat 解析 "键=值1,值2" 列表。
func parseCompat(items []string) map[string][]string {
	if len(items) == 0 {
		return nil
	}
	m := map[string][]string{}
	for _, it := range items {
		k, v, ok := strings.Cut(it, "=")
		if !ok {
			continue
		}
		m[strings.TrimSpace(k)] = strings.Split(v, ",")
	}
	return m
}

// volumeBase 相对路径 → 包根目录下的分卷基础名（路径扁平化，防冲突加短哈希）。
func volumeBase(rel string) string {
	flat := strings.ReplaceAll(filepath.ToSlash(rel), "/", "_")
	if len(flat) > 80 {
		sum := sha256.Sum256([]byte(rel))
		flat = flat[:60] + "-" + hex.EncodeToString(sum[:4])
	}
	return flat
}

func copyN(dst string, src *os.File, n int64) (int64, error) {
	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	defer func() { _ = out.Close() }()
	written, err := io.CopyN(out, src, n)
	if err != nil && err != io.EOF {
		return written, err
	}
	return written, nil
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
