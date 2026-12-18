package main

// cmd_usage 实现 `ai-stack usage`：本地用量查看与 CSV 导出（PRD F-E03）。
//
// 用法:
//   ai-stack usage status  [--db <SQLite 路径>]
//   ai-stack usage export  --db <SQLite 路径> --tenant <租户> [--out <CSV 路径>]
import (
	"fmt"
	"path/filepath"
	"strings"

	usagepkg "ai-stack/internal/usage"
)

func cmdUsage(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("用法: ai-stack usage <status|export> [flags]")
	}
	var dbPath, tenant, out string
	dbPath = "/data/ai-stack/usage.db" // 默认数据目录（/data 落盘）
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--db" && i+1 < len(args)-0:
			i++
			dbPath = args[i]
		case strings.HasPrefix(args[i], "--db="):
			dbPath = strings.TrimPrefix(args[i], "--db=")
		case args[i] == "--tenant" && i+1 < len(args):
			i++
			tenant = args[i]
		case strings.HasPrefix(args[i], "--tenant="):
			tenant = strings.TrimPrefix(args[i], "--tenant=")
		case args[i] == "--out" && i+1 < len(args):
			i++
			out = args[i]
		case strings.HasPrefix(args[i], "--out="):
			out = strings.TrimPrefix(args[i], "--out=")
		default:
			return fmt.Errorf("未知参数: %s", args[i])
		}
	}
	switch args[0] {
	case "status":
		s, err := usagepkg.OpenStore(dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		n, err := s.PendingCount()
		if err != nil {
			return err
		}
		fmt.Printf("本地用量库: %s\n待上报条数: %d（断网期间自动积压，恢复后补传）\n", dbPath, n)
		return nil
	case "export":
		if tenant == "" {
			return fmt.Errorf("--tenant 必填（按租户分区导出）")
		}
		if out == "" {
			out = filepath.Join(filepath.Dir(dbPath), tenant+"-usage.csv")
		}
		s, err := usagepkg.OpenStore(dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		n, err := s.ExportCSV(tenant, out)
		if err != nil {
			return err
		}
		fmt.Printf("✓ 导出 %s 院 %d 条用量 → %s\n", tenant, n, out)
		return nil
	default:
		return fmt.Errorf("未知子命令 usage %s（支持 status|export）", args[0])
	}
}
