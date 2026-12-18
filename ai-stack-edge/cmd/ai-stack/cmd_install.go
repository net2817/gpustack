package main

// cmd_install 实现 `ai-stack install`：院端统一安装入口（PRD F-E09）。
//
// 用法:
//   ai-stack install                     # 交互式（逐项提问）
//   ai-stack install --silent --tenant <租户ID>   # 静默模式（批量部署）
// 可选: --config-dir / --data-dir / --upstream / --systemd / --skip-preflight
import (
	"fmt"
	"strings"

	"ai-stack/internal/installer"
)

func cmdInstall(args []string) error {
	var o installer.Options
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
		case args[i] == "--silent":
			o.Silent = true
		case args[i] == "--systemd":
			o.Systemd = true
		case args[i] == "--skip-preflight":
			o.SkipPreflight = true
		case args[i] == "--tenant" && take(&o.TenantID):
		case args[i] == "--upstream" && take(&o.Upstream):
		case args[i] == "--config-dir" && take(&o.ConfigDir):
		case args[i] == "--data-dir" && take(&o.DataDir):
		case strings.HasPrefix(args[i], "--tenant="):
			o.TenantID = strings.TrimPrefix(args[i], "--tenant=")
		case strings.HasPrefix(args[i], "--upstream="):
			o.Upstream = strings.TrimPrefix(args[i], "--upstream=")
		case strings.HasPrefix(args[i], "--config-dir="):
			o.ConfigDir = strings.TrimPrefix(args[i], "--config-dir=")
		case strings.HasPrefix(args[i], "--data-dir="):
			o.DataDir = strings.TrimPrefix(args[i], "--data-dir=")
		default:
			return fmt.Errorf("未知参数: %s", args[i])
		}
	}
	if o.Upstream == "-" {
		o.Upstream = "" // 交互时给默认值
	}
	_, err := installer.Run(o)
	return err
}
