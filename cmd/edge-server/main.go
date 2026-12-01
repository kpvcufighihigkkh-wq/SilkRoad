package main

import (
	"context"
	"database/sql"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yourusername/igh-silkroad/internal/config"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	enthook "github.com/yourusername/igh-silkroad/internal/database/ent/hook"
	"github.com/yourusername/igh-silkroad/internal/server"
	"github.com/yourusername/igh-silkroad/internal/service"
	"github.com/yourusername/igh-silkroad/internal/sync/edge"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"
)

// configFlag 是 -config 参数：YAML 配置文件路径。
// 优先级高于 CONFIG_FILE 环境变量；两者都为空时纯环境变量启动。
var configFlag = flag.String("config", "", "YAML 配置文件路径（未指定时读取 CONFIG_FILE 环境变量）")

// loadConfig 抽出启动配置装配，便于在测试中验证 -config/CONFIG_FILE 的优先级。
func loadConfig(flagValue string) (*config.Config, error) {
	return config.LoadFromFlag(flagValue, config.RoleEdge)
}

func main() {
	log.Println("🚀 Starting IGH Edge Server...")
	flag.Parse()

	cfg, err := loadConfig(*configFlag)
	if err != nil {
		// 配置非法必须启动即退出：带病运行会绑定端口并对外提供半残服务。
		log.Fatalf("❌ 配置加载失败: %v", err)
	}
	// 启动日志只打印来源（路径/环境变量），绝不打印密钥值。
	log.Printf("🔧 配置来源: %s", cfg.Source)

	edgeID := cfg.EdgeID
	dbPath := cfg.DatabasePath
	port := cfg.Port

	// 与 Center 对齐：非开发环境不得使用默认密钥。边端 token 是工位写接口
	// 的唯一凭证，默认密钥是公开的——沿用等于允许任何人伪造任意本地用户的
	// token 绕过登录（requireEdgeActiveUser 只校验用户存在且启用）。默认值
	// 不是「方便本地启动」，而是「生产上必然出错」，故直接拒启
	// （空 ENV 视同 development，与 Center 语义一致）。
	jwtSecret := cfg.JWTSecret
	env := cfg.Env
	if env != "development" && jwtSecret == config.DefaultEdgeJWTSecret {
		log.Fatalf("❌ 生产环境必须设置 JWT_SECRET（当前为默认值）。" +
			"边端 token 是工位写接口的唯一凭证，默认密钥可被用来伪造任意用户身份")
	}

	centerURL := cfg.CenterURL

	// 访问 Center 上传端点的设备凭证。
	//
	// 缺失时直接退出，而不是告警后继续：Center 会对缺少有效凭证的上传
	// 返回 401，而上传器把非 200 一律计入重试。凭默认 5m 间隔，约 25 分钟
	// 后所有 pending 记录都会被标记为 failed，且本仓库没有任何回收路径 ——
	// 那是不可恢复的数据丢失，比启动失败严重得多。
	// 这与本文件对其它致命配置的处理一致（如 sqlite 打开失败）。
	centerToken := cfg.CenterToken
	if centerToken == "" {
		log.Fatal("❌ CENTER_TOKEN 未配置：无法向 Center 上传。" +
			"请先用 POST /v1/edges/:code/token 获取凭证后再启动")
	}

	// 兜底重试间隔，实时上传由业务操作触发。
	// 非正/无法解析的取值已在 config.Load 中被拒绝，不会走到 time.NewTicker 的 panic。
	syncInterval := cfg.SyncInterval

	// 连接SQLite数据库
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		log.Fatalf("❌ Failed opening connection to sqlite: %v", err)
	}

	// 启用外键约束
	if _, err := db.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		log.Fatalf("❌ Failed to enable foreign keys: %v", err)
	}

	// 创建Ent客户端
	drv := entsql.OpenDB(dialect.SQLite, db)
	client := ent.NewClient(ent.Driver(drv))
	defer client.Close()

	// 脏标记：业务字段被修改时自动把记录重置为待同步。
	// 必须挂在 Edge 侧 —— Center 不采集数据，置脏没有消费者。
	client.Use(enthook.NewDirtyMarker())

	log.Println("✅ Database connected:", dbPath)

	// 自动迁移schema
	ctx := context.Background()
	if err := client.Schema.Create(ctx); err != nil {
		log.Printf("⚠️  Schema migration warning: %v", err)
	}

	// 首次启动初始化本地管理员。
	//
	// 边端不向 Center 同步账号：账号在本机独立存在，离线时也必须能登录。
	// 初始化只在 users 表为空时生效，二次启动不新增、不覆盖。
	// 密码来源仅两处：EDGE_ADMIN_PASSWORD，或 service 用 crypto/rand 生成；
	// 仓库里没有任何写死的边端默认密码。
	bootstrap, err := service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{
		Username: cfg.EdgeAdminUsername,
		Password: cfg.EdgeAdminPassword,
		Disabled: cfg.EdgeBootstrapDisable,
	})
	if err != nil {
		// 配置错误或建号失败都应启动即退出：静默继续会让现场面对一个
		// 「服务在跑但没人能登录」的边端，比启动失败更难排查。
		log.Fatalf("❌ 初始管理员初始化失败: %v", err)
	}
	switch {
	case bootstrap.Skipped && bootstrap.UserCount == 0:
		log.Println("🚨 高危：EDGE_BOOTSTRAP_DISABLE=1 且本地没有任何账号。" +
			"所有工位写接口将返回 401；请用 cmd/edge-user 预置账号后再投入生产。")
	case bootstrap.Created && bootstrap.GeneratedPassword != "":
		log.Printf("⚠️  首次启动已创建边端管理员 %q。", bootstrap.Username)
		log.Printf("⚠️  一次性临时密码（仅显示这一次）：%s", bootstrap.GeneratedPassword)
		log.Println("⚠️  生产必须修改该初始密码：用 cmd/edge-user reset-password 重置，" +
			"不要沿用随机生成的初始值。")
	case bootstrap.Created:
		log.Printf("⚠️  首次启动已按 EDGE_ADMIN_USERNAME/EDGE_ADMIN_PASSWORD 创建边端管理员 %q。", bootstrap.Username)
		log.Println("⚠️  生产必须修改该初始密码：用 cmd/edge-user reset-password 重置。" +
			"EDGE_ADMIN_PASSWORD 只用于首次建号，改密码后请从环境配置中移除。")
	}

	// 创建Edge服务器
	edgeServer := server.NewEdgeServer(client, edgeID, centerURL, jwtSecret, centerToken, port)

	// 同步调度器（网络故障后的兜底重试）
	syncCtx, syncCancel := context.WithCancel(context.Background())
	defer syncCancel()

	scheduler := edge.NewScheduler(edgeServer.Uploader(), syncInterval)
	scheduler.Start(syncCtx)

	log.Printf("✅ Edge server initialized (ID: %s)", edgeID)
	log.Printf("🔄 兜底同步间隔: %s", syncInterval)
	log.Println("📖 API endpoints:")
	log.Printf("   - Health: http://localhost:%d/health", port)
	log.Printf("   - Doffing: POST http://localhost:%d/v1/doffing", port)
	log.Printf("   - Bobbins: http://localhost:%d/v1/bobbins", port)

	// 启动服务器
	go func() {
		if err := edgeServer.Start(); err != nil {
			log.Fatalf("❌ Server error: %v", err)
		}
	}()

	// 优雅关闭
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("⏹️  Shutting down edge server...")

	// 先停调度器，避免关闭过程中仍有上传在飞行
	scheduler.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := edgeServer.Shutdown(ctx); err != nil {
		log.Printf("❌ Server forced to shutdown: %v", err)
	}

	log.Println("✅ Edge server stopped")
}
