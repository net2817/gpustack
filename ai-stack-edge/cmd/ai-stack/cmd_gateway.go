package main

// cmd_gateway 实现 `ai-stack gateway`：院端轻网关 + 状态页（PRD F-E07 / F-E08）。
//
// 用法: ai-stack gateway --config /etc/ai-stack/gateway.yaml
//
//   - 代理端口：API Key 鉴权、按 Key 限流、Token 计量落本地库
//   - 状态端口：只读状态页（服务/GPU/模型/模式/用量 + 日志查看 + 一键重启）
import (
	"fmt"
	"net/http"
	"os"
	"strings"

	"ai-stack/internal/gateway"
	"ai-stack/internal/status"
	usagepkg "ai-stack/internal/usage"
)

func cmdGateway(args []string) error {
	var cfgPath string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--config" && i+1 < len(args):
			i++
			cfgPath = args[i]
		case strings.HasPrefix(args[i], "--config="):
			cfgPath = strings.TrimPrefix(args[i], "--config=")
		default:
			return fmt.Errorf("未知参数: %s", args[i])
		}
	}
	if cfgPath == "" {
		cfgPath = "/etc/ai-stack/gateway.yaml"
	}
	cfg, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	if err := gateway.EnsureDir(cfg.UsageDB); err != nil {
		return fmt.Errorf("创建计量库目录失败: %w", err)
	}
	store, err := usagepkg.OpenStore(cfg.UsageDB)
	if err != nil {
		return fmt.Errorf("打开计量库失败: %w", err)
	}
	defer func() { _ = store.Close() }()

	gw, err := gateway.New(cfg, store)
	if err != nil {
		return err
	}

	st := status.New(status.Deps{
		TenantID: cfg.TenantID,
		Mode:     envMode(),
		Model:    envModel(),
		Upstream: cfg.Upstream,
		UsageDB:  cfg.UsageDB,
		LogFile:  cfg.LogFile,
		RestartCmd: cfg.RestartCmd,
	})

	errCh := make(chan error, 2)
	if cfg.StatusListen != "" {
		go func() {
			fmt.Printf("状态页:   http://0.0.0.0%s（信息科浏览器直接访问）\n", cfg.StatusListen)
			errCh <- http.ListenAndServe(cfg.StatusListen, st)
		}()
	}
	go func() {
		fmt.Printf("轻网关:   %s → %s（%d 个系统 Key，按 Key 限流，计量落 %s）\n",
			cfg.Listen, cfg.Upstream, len(cfg.Keys), cfg.UsageDB)
		errCh <- http.ListenAndServe(cfg.Listen, gw)
	}()
	if err := <-errCh; err != nil {
		fmt.Fprintf(os.Stderr, "网关退出: %v\n", err)
		return err
	}
	return nil
}

// envMode/envModel 从环境变量读展示信息（配置目录化）。
func envMode() string {
	if v := os.Getenv("AI_STACK_MODE"); v != "" {
		return v
	}
	return "offline"
}

func envModel() string {
	if v := os.Getenv("AI_STACK_MODEL"); v != "" {
		return v
	}
	return "未知（未设置 AI_STACK_MODEL）"
}
