package main

// cmd_import 实现 `ai-stack import`：从 U 盘导入离线包（PRD F-E01）。
//
// 用法: ai-stack import <包目录> [--target <存储根目录>] [--vendor <厂商>]
//
// 行为：
//   - 逐文件 sha256 校验，任一不符中止并报出期望/实际哈希
//   - 分卷按清单顺序自动合并
//   - --vendor 只导入该厂商子树，导入前检查磁盘余量
//   - 幂等：重复导入同一包自动跳过；失败重跑不留半残状态
import (
	"fmt"
	"strings"

	"ai-stack/internal/offline"
)

func cmdImport(args []string) error {
	var pkgDir, target, vendor string
	target = "/data/ai-stack/packages" // 默认存储根目录
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--target" && i+1 < len(args):
			i++
			target = args[i]
		case args[i] == "--vendor" && i+1 < len(args):
			i++
			vendor = args[i]
		case strings.HasPrefix(args[i], "--target="):
			target = strings.TrimPrefix(args[i], "--target=")
		case strings.HasPrefix(args[i], "--vendor="):
			vendor = strings.TrimPrefix(args[i], "--vendor=")
		case pkgDir == "":
			pkgDir = args[i]
		default:
			return fmt.Errorf("多余参数: %s；用法: ai-stack import <包目录> [--target <目录>] [--vendor <厂商>]", args[i])
		}
	}
	if pkgDir == "" {
		return fmt.Errorf("用法: ai-stack import <包目录> [--target <存储根目录>] [--vendor <厂商>]")
	}

	res, err := offline.Import(offline.ImportOptions{
		PackageDir: pkgDir,
		TargetDir:  target,
		Vendor:     vendor,
	})
	if err != nil {
		return err
	}
	if res.AlreadyImported {
		fmt.Printf("✓ 该包已导入过（幂等跳过）: %s\n", res.Target)
		return nil
	}
	verb := "导入完成"
	if vendor != "" {
		verb = fmt.Sprintf("导入完成（厂商 %s）", vendor)
	}
	fmt.Printf("✓ %s: %d 个文件 → %s\n", verb, res.ImportedFiles, res.Target)
	return nil
}
