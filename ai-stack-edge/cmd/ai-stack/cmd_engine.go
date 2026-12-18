package main

// cmd_engine 实现 `ai-stack engine`：引擎生命周期守护（PRD F-E06）。
//
// 用法:
//   ai-stack engine run --spec engine.json   启动引擎并持续守护（Ctrl-C 退出）
//   ai-stack engine status --spec engine.json  查询当前状态（JSON）
import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"ai-stack/internal/engine"
)

func cmdEngine(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: ai-stack engine <run|status> --spec engine.json")
	}
	fs := flag.NewFlagSet("engine", flag.ContinueOnError)
	specFile := fs.String("spec", "", "引擎规格 JSON 文件路径")
	switch args[0] {
	case "run":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return engineRun(*specFile)
	case "status":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return engineStatus(*specFile)
	default:
		return fmt.Errorf("未知子命令: %s", args[0])
	}
}

func loadSpec(path string) (engine.Spec, error) {
	var spec engine.Spec
	raw, err := os.ReadFile(path)
	if err != nil {
		return spec, fmt.Errorf("读取规格失败: %w", err)
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return spec, fmt.Errorf("规格解析失败: %w", err)
	}
	if spec.HealthPath == "" {
		spec.HealthPath = "/health"
	}
	return spec, nil
}

func engineRun(specFile string) error {
	spec, err := loadSpec(specFile)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	fmt.Printf("[engine] 预检中（显存/架构）…\n")
	sup := engine.NewSupervisor(&engine.DockerRunner{})
	start := time.Now()
	if err := sup.Start(ctx, spec); err != nil {
		fmt.Fprintf(os.Stderr, "✗ 启动失败: %v\n", err)
		return err
	}
	fmt.Printf("✓ 引擎就绪（耗时 %v）: %s\n", time.Since(start).Round(time.Millisecond), spec.Name)
	fmt.Printf("守护中…（异常退出自动重启 ≤3 次，健康检查最长 600s）\n")
	go func() {
		last := sup.Status()
		for {
			time.Sleep(500 * time.Millisecond)
			now := sup.Status()
			if now.State != last.State || now.Message != last.Message || now.Restarts != last.Restarts {
				ts := time.Now().Format("15:04:05.000")
				fmt.Printf("[%s] 状态: %s → %s | 重启 %d/%d | %s\n", ts, last.State, now.State, now.Restarts, 3, now.Message)
				last = now
			}
		}
	}()
	sup.Watch(ctx)
	return nil
}

func engineStatus(specFile string) error {
	spec, err := loadSpec(specFile)
	if err != nil {
		return err
	}
	sup := engine.NewSupervisor(&engine.DockerRunner{})
	_ = spec
	fmt.Println(string(sup.StatusJSON()))
	return nil
}
