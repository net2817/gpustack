// cmd/mcp：PRIME 控制面 MCP Server 入口（F-T-09）。
// 用法：pime-mcp --db /data/pime/db/cloud.db [--mcp-write]
// 接入 Claude Code / Cursor 见 PRIME-MCP接入指南-20261219.md。
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"

	"ai-stack-cloud/internal/mcp"
	_ "modernc.org/sqlite"
)

func main() {
	dbPath := flag.String("db", "/data/pime/db/cloud.db", "控制面 SQLite（只读工具数据源）")
	write := flag.Bool("mcp-write", false, "启用写工具（scale_deployment；回调审计由部署层承担）")
	flag.Parse()
	db, err := sql.Open("sqlite", *dbPath)
	if err != nil {
		log.Fatalf("打开数据库: %v", err)
	}
	defer func() { _ = db.Close() }()
	s := mcp.New(db, *write)
	if *write {
		s.SetScaleFunc(func(name string, replicas int) (string, error) {
			// 写回调：经 console deps 注入（本入口为纯 stdio agent 面——
			// scale 执行需要 depCtrl，部署形态由 server 装配提供；独立入口返回明确错误）
			return "", fmt.Errorf("独立 mcp 入口未接 scale 执行链（经 server --mcp-write 装配或注入回调）")
		})
	}
	log.Printf("PRIME MCP Server 启动（stdio；write=%v；工具 %d 个）", *write, len(s.ToolNames()))
	if err := s.ServeStdioOS(); err != nil {
		log.Fatalf("stdio 退出: %v", err)
	}
}
