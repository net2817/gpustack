package main

// cmd_pkgbuild 实现 `ai-stack pkgbuild`：云端离线包构建（PRD F-C12）。
//
// 用法:
//   ai-stack pkgbuild --src <源目录> --pkg-id <ID> --version <版本> --out <输出包目录>
//                     [--desc <描述>] [--volume-mb 4096] [--compat 键=值1,值2 ...]
//
// 产物与院端 `ai-stack import` 共用同一清单 schema，构建完成自动做一次校验性导入。
import (
	"fmt"
	"strings"

	"ai-stack/internal/pkgbuild"
)

func cmdPkgbuild(args []string) error {
	var src, pkgID, version, out, desc string
	var volumeMB int64
	var compat []string
	for i := 0; i < len(args); i++ {
		take := func(dst *string) bool {
			if i+1 < len(args) {
				*dst = args[i+1]
				i++
				return true
			}
			return false
		}
		switch {
		case args[i] == "--src" && take(&src):
		case args[i] == "--pkg-id" && take(&pkgID):
		case args[i] == "--version" && take(&version):
		case args[i] == "--out" && take(&out):
		case args[i] == "--desc" && take(&desc):
		case args[i] == "--volume-mb" && i+1 < len(args):
			i++
			if _, err := fmt.Sscanf(args[i], "%d", &volumeMB); err != nil {
				return fmt.Errorf("--volume-mb 需要整数: %s", args[i])
			}
		case strings.HasPrefix(args[i], "--volume-mb="):
			if _, err := fmt.Sscanf(strings.TrimPrefix(args[i], "--volume-mb="), "%d", &volumeMB); err != nil {
				return fmt.Errorf("--volume-mb 需要整数")
			}
		case args[i] == "--compat" && i+1 < len(args):
			i++
			compat = append(compat, args[i])
		case strings.HasPrefix(args[i], "--compat="):
			compat = append(compat, strings.TrimPrefix(args[i], "--compat="))
		default:
			return fmt.Errorf("未知参数: %s", args[i])
		}
	}
	res, err := pkgbuild.Build(pkgbuild.Options{
		SrcDir: src, PackageID: pkgID, Version: version, Desc: desc,
		OutDir: out, VolumeMB: volumeMB, Compat: compat,
	})
	if err != nil {
		return err
	}
	fmt.Printf("✓ 构建完成: %s\n  文件 %d 个（含 %d 个分卷），共 %d MiB\n  清单摘要: %s\n  已通过 E01 导入器自校验\n",
		res.OutDir, res.Files, res.Volumes, res.TotalBytes>>20, res.ManifestHash[:16]+"…")
	return nil
}
