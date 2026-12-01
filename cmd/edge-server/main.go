package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yourusername/igh-silkroad/internal/database/ent"
	enthook "github.com/yourusername/igh-silkroad/internal/database/ent/hook"
	"github.com/yourusername/igh-silkroad/internal/server"
	"github.com/yourusername/igh-silkroad/internal/service"
	"github.com/yourusername/igh-silkroad/internal/sync/edge"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"
)

// defaultSyncInterval SYNC_INTERVAL 未配置或取值非法时的兜底间隔
const defaultSyncInterval = 5 * time.Minute

// parseSyncInterval 解析 SYNC_INTERVAL，任何非法取值都回退到默认值。
//
// 必须同时校验解析错误与取值本身：time.ParseDuration("0")、"0s"、"-5m"
// 都返回 err == nil，但把非正值交给 time.NewTicker 会在调度 goroutine 内
// panic（"non-positive interval for NewTicker"）并终止进程。
func parseSyncInterval(raw string) time.Duration {
	if raw == "" {
		return defaultSyncInterval
	}

	interval, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		log.Printf("⚠️  SYNC_INTERVAL 解析失败 (%v)，回退到 %s", err, defaultSyncInterval)
		return defaultSyncInterval
	case interval <= 0:
		log.Printf("⚠️  SYNC_INTERVAL 必须为正数 (得到 %s)，回退到 %s", interval, defaultSyncInterval)
		return defaultSyncInterval
	default:
		return interval
	}
}

func main() {
	log.Println("🚀 Starting IGH Edge Server...")

	// 获取配置
	edgeID := os.Getenv("EDGE_ID")
	if edgeID == "" {
		edgeID = "edge-001" // 默认边端ID
	}

	dbPath := os.Getenv("DATABASE_PATH")
	if dbPath == "" {
		dbPath = "./edge.db" // 默认SQLite路径
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8081" // 默认端口
	}

	// 与 Center 对齐：非开发环境不得使用默认密钥。边端 token 是工位写接口
	// 的唯一凭证，默认密钥是公开的——沿用等于允许任何人伪造任意本地用户的
	// token 绕过登录（requireEdgeActiveUser 只校验用户存在且启用）。默认值
	// 不是「方便本地启动」，而是「生产上必然出错」，故直接拒启
	// （空 ENV 视同 development，与 Center 的 getEnv 语义一致）。
	const defaultJWTSecret = "edge-secret-key-change-in-production"
	jwtSecret := os.Getenv("JWT_SECRET")
	if jwtSecret == "" {
		jwtSecret = defaultJWTSecret
	}
	env := os.Getenv("ENV")
	if env == "" {
		env = "development"
	}
	if env != "development" && jwtSecret == defaultJWTSecret {
		log.Fatalf("❌ 生产环境必须设置 JWT_SECRET（当前为默认值）。" +
			"边端 token 是工位写接口的唯一凭证，默认密钥可被用来伪造任意用户身份")
	}

	centerURL := os.Getenv("CENTER_URL")
	if centerURL == "" {
		centerURL = "http://localhost:8201" // 默认中心端地址（V6 固定 8201）
	}

	// 访问 Center 上传端点的设备凭证。
	//
	// 缺失时直接退出，而不是告警后继续：Center 会对缺少有效凭证的上传
	// 返回 401，而上传器把非 200 一律计入重试。凭默认 5m 间隔，约 25 分钟
	// 后所有 pending 记录都会被标记为 failed，且本仓库没有任何回收路径 ——
	// 那是不可恢复的数据丢失，比启动失败严重得多。
	// 这与本文件对其它致命配置的处理一致（如 sqlite 打开失败）。
	centerToken := os.Getenv("CENTER_TOKEN")
	if centerToken == "" {
		log.Fatal("❌ CENTER_TOKEN 未配置：无法向 Center 上传。" +
			"请先用 POST /v1/edges/:code/token 获取凭证后再启动")
	}

	// 兜底重试间隔，实时上传由业务操作触发
	syncInterval := parseSyncInterval(os.Getenv("SYNC_INTERVAL"))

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
		Username: os.Getenv("EDGE_ADMIN_USERNAME"),
		Password: os.Getenv("EDGE_ADMIN_PASSWORD"),
		Disabled: os.Getenv("EDGE_BOOTSTRAP_DISABLE") == "1",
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
	portInt := 8081
	fmt.Sscanf(port, "%d", &portInt)

	edgeServer := server.NewEdgeServer(client, edgeID, centerURL, jwtSecret, centerToken, portInt)

	// 同步调度器（网络故障后的兜底重试）
	syncCtx, syncCancel := context.WithCancel(context.Background())
	defer syncCancel()

	scheduler := edge.NewScheduler(edgeServer.Uploader(), syncInterval)
	scheduler.Start(syncCtx)

	log.Printf("✅ Edge server initialized (ID: %s)", edgeID)
	log.Printf("🔄 兜底同步间隔: %s", syncInterval)
	log.Println("📖 API endpoints:")
	log.Printf("   - Health: http://localhost:%s/health", port)
	log.Printf("   - Doffing: POST http://localhost:%s/v1/doffing", port)
	log.Printf("   - Bobbins: http://localhost:%s/v1/bobbins", port)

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
