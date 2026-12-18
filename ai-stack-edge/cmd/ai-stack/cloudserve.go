// cloudserve 命令：启动云端用量接收服务（Phase 3，PRD C04/C01/E10 接收端）。
//
// 用法:
//   ai-stack cloudserve --db /data/pime/cloud.db --addr :8200 \
//     --token-file /data/pime/tenant-tokens.json
//
// tenant-tokens.json 格式（token → tenant，由运营侧生成，权限 600）:
//   {"tokens": {"tok-abc123": "hospital-A", "mgr-token": "*"}}
//
// "*" 租户为管理凭证，可调 GET /api/v1/usage/summary 汇总查询（PIME 控制台数据源）。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"ai-stack/internal/cloudserver"
)

func cmdCloudserve(args []string) error {
	fs := flag.NewFlagSet("cloudserve", flag.ContinueOnError)
	dbPath := fs.String("db", "/data/pime/cloud.db", "SQLite 存储路径")
	addr := fs.String("addr", ":8200", "监听地址")
	tokenFile := fs.String("token-file", "", "凭证映射文件（JSON: {\"tokens\":{token:tenant}}）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	s, err := cloudserver.NewServer(*dbPath)
	if err != nil {
		return fmt.Errorf("打开云端存储: %w", err)
	}
	defer func() { _ = s.Close() }()

	if *tokenFile != "" {
		raw, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fmt.Errorf("读取凭证文件: %w", err)
		}
		var m struct {
			Tokens map[string]string `json:"tokens"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("解析凭证文件: %w", err)
		}
		for tk, tn := range m.Tokens {
			if err := s.SetToken(tk, tn); err != nil {
				return fmt.Errorf("绑定凭证: %w", err)
			}
		}
		fmt.Printf("已加载 %d 个凭证\n", len(m.Tokens))
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		fmt.Println("收到退出信号，关闭…")
		_ = srv.Close()
	}()

	fmt.Printf("PIME 云端用量接收服务 · 监听 %s · 存储 %s\n", *addr, *dbPath)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	fmt.Println("已退出")
	return nil
}
