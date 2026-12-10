// db-backup 是一次性备份命令（NFR-044），适合交给计划任务/定时器调用。
//
// 用法：
//
//	db-backup -role center -dir C:\IGH\backups
//	db-backup -role edge   -dir C:\IGH\backups
//
// 数据源默认取环境变量（中心端 DATABASE_URL、边端 DATABASE_PATH），
// 也可用 -source 显式指定。备份成功后按 -keep-days 清理过期文件；
// 校验失败的残缺文件会被删除并以非零退出码结束，计划任务能据此告警。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/yourusername/igh-silkroad/internal/backup"
)

func main() {
	var (
		role      = flag.String("role", "", "备份对象：center（PostgreSQL）或 edge（SQLite）")
		source    = flag.String("source", "", "中心端 PostgreSQL DSN 或边端 SQLite 文件；默认读 DATABASE_URL / DATABASE_PATH")
		dir       = flag.String("dir", "backups", "备份目录")
		keepDays  = flag.Int("keep-days", 30, "保留天数；<=0 表示不清理")
		pgDump    = flag.String("pg-dump", "pg_dump", "pg_dump 可执行文件路径")
		pgRestore = flag.String("pg-restore", "pg_restore", "pg_restore 可执行文件路径（用于校验备份）")
		timeout   = flag.Duration("timeout", 10*time.Minute, "备份超时")
	)
	flag.Parse()

	kind := backup.Kind(strings.ToLower(strings.TrimSpace(*role)))
	if kind != backup.KindCenter && kind != backup.KindEdge {
		fmt.Fprintln(os.Stderr, "用法: db-backup -role center|edge [-dir 备份目录] [-keep-days 30]")
		os.Exit(2)
	}

	src := strings.TrimSpace(*source)
	if src == "" {
		if kind == backup.KindCenter {
			src = strings.TrimSpace(os.Getenv("DATABASE_URL"))
		} else {
			src = strings.TrimSpace(os.Getenv("DATABASE_PATH"))
		}
	}
	if src == "" {
		log.Fatalf("未指定数据源：请传入 -source 或设置 %s", sourceEnvName(kind))
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cfg := &backup.Config{
		Kind:      kind,
		Source:    src,
		Dir:       *dir,
		KeepDays:  *keepDays,
		PgDump:    *pgDump,
		PgRestore: *pgRestore,
	}
	result, err := cfg.Backup(ctx)
	if result != nil {
		log.Printf("✅ 备份完成: %s（%.1f KiB）", result.Path, float64(result.Bytes)/1024)
		for _, removed := range result.Removed {
			log.Printf("🧹 已清理过期备份: %s", removed)
		}
	}
	if err != nil {
		log.Fatalf("❌ 备份失败: %v", err)
	}
}

func sourceEnvName(kind backup.Kind) string {
	if kind == backup.KindCenter {
		return "DATABASE_URL"
	}
	return "DATABASE_PATH"
}
