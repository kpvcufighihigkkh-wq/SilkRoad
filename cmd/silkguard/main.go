package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yourusername/igh-silkroad/internal/app"
	"github.com/yourusername/igh-silkroad/internal/logging"
	"github.com/yourusername/igh-silkroad/internal/silkguard"
)

// shutdownTimeout 限制优雅关闭的时长，与 center/edge 保持一致。
const shutdownTimeout = 5 * time.Second

// configFlag 是 -config 参数；未指定时读取 SILKGUARD_CONFIG 环境变量。
// 与其他两个入口一致：配置文件描述整套 HA 拓扑，环境变量只覆盖地址与口令。
var configFlag = flag.String("config", "", "YAML 配置文件路径（未指定时读取 SILKGUARD_CONFIG 环境变量）")

func main() {
	log.Println("🛡️  Starting IGH-SilkGuard...")
	flag.Parse()

	path := *configFlag
	if path == "" {
		path = os.Getenv("SILKGUARD_CONFIG")
	}
	if path == "" {
		log.Fatal("❌ 必须用 -config 或 SILKGUARD_CONFIG 指定配置文件：主备角色与对端地址不能靠猜")
	}

	cfg, err := silkguard.Load(path)
	if err != nil {
		log.Fatalf("❌ 配置加载失败: %v", err)
	}
	log.Printf("🔧 配置来源: %s", cfg.Source)

	logCloser, err := logging.Setup(cfg.LogFile, "silkguard")
	if err != nil {
		log.Fatalf("❌ LOG_FILE 初始化失败: %v", err)
	}
	_ = logCloser

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := silkguard.New(cfg)
	if err != nil {
		log.Printf("❌ 初始化失败: %v", err)
		logging.Close()
		os.Exit(1)
	}

	if err := app.Serve(ctx, srv, shutdownTimeout); err != nil {
		log.Printf("❌ %v", err)
		logging.Close()
		os.Exit(1)
	}

	log.Println("✅ SilkGuard stopped")
	logging.Close()
}
