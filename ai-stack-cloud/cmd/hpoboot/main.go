// Package hpoboot 一次性装配：hpo_sweeps 建表（server 未接线 hpo.New——
// 真机 sweep 联测先用建表引导；server 接线列 C 组）。
package main

import (
	"database/sql"
	"log"
	"os"

	"ai-stack-cloud/internal/hpo"
	_ "modernc.org/sqlite"
)

// hpoboot：pime-server 启动时未建 hpo_sweeps 表（hpo.New 未接线）——
// 本引导程序只建表（幂等），不动数据。真机联测 sweep 行由此可用。
func main() {
	dbPath := os.Getenv("PIME_DB")
	if dbPath == "" {
		dbPath = "/data/pime/db/cloud.db"
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if _, err := hpo.NewStore(db); err != nil {
		log.Fatal(err)
	}
	log.Println("hpo_sweeps 表就绪")
}
