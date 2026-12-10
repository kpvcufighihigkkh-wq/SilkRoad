package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yourusername/igh-silkroad/internal/app"
	"github.com/yourusername/igh-silkroad/internal/config"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/logging"
	"github.com/yourusername/igh-silkroad/internal/server"
	"github.com/yourusername/igh-silkroad/internal/telemetry"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
)

// shutdownTimeout 限制优雅关闭的时长。
//
// 本地进程收到 Ctrl+C/SIGTERM 时不应无限等待；Windows 服务化后 SCM 的
// 停止流程也有等待上限，两条路径统一用同一个值。
const shutdownTimeout = 5 * time.Second

// 数据库连接重试与连接池参数。
//
// maxConnectRetries 是重试次数（不含首次尝试）：8 次重试，共 9 次尝试，
// 与 SRS NFR-082、EDGE-092 的「最多 8 次」口径一致。
// 退避间隔为 connectRetryBase * 2^(n-1)，即 1s/2s/4s/…/128s，累计约 4 分 15 秒。
// 库重启或备机切换通常落在该窗口内；超过仍连不上说明不是瞬时故障，
// 继续等待只会推迟运维介入，因此到此为止，由 main 以非零码退出。
const (
	maxConnectRetries = 8
	connectRetryBase  = time.Second

	// dbConnectTimeout 限制单次 Ping 的时长。
	// lib/pq 默认不设拨号超时：对端丢包（而非拒绝）时连接会一直挂住，
	// 重试循环根本无从触发，所以每次尝试都必须自带截止时间。
	dbConnectTimeout = 5 * time.Second

	// 连接池按 size=s（单机小规模）定：中心端并发主要来自边端上传与看板查询，
	// 8 个连接足够；idle 取一半，避免备机长期占着用不到的空闲连接。
	dbMaxOpenConns    = 8
	dbMaxIdleConns    = 4
	dbConnMaxLifetime = 30 * time.Minute
)

// poolConfig 汇总连接池参数，便于测试断言「代码常量 == 实际池参数」。
type poolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

// centerPoolConfig 是池参数的唯一来源：openCenterDB 与测试都从这里取值，
// 防止常量与池设置各写一份、日后改一处漏一处。
func centerPoolConfig() poolConfig {
	return poolConfig{
		MaxOpenConns:    dbMaxOpenConns,
		MaxIdleConns:    dbMaxIdleConns,
		ConnMaxLifetime: dbConnMaxLifetime,
	}
}

// openPool 打开 *sql.DB 并应用池参数。
//
// driverName 与池参数分开传入，是为了让单测用内存假驱动验证池参数确实生效：
// database/sql 的 Stats 只暴露 MaxOpenConnections，idle 与 lifetime
// 只能靠行为或注入配置来验证。
func openPool(driverName, dsn string, cfg poolConfig) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	return db, nil
}

// connectWithRetry 执行 try，失败后按 base 指数退避：8 次重试，共 9 次尝试。
// 成功返回 nil；全部失败返回最后一次尝试的错误。
//
// retrySleep 可注入，测试无需真实等待；生产用 sleepWithContext，退避等待
// 同样可被 ctx 打断 —— 否则停机会先站完最长 128s 的一次退避。
// ctx 取消后立即返回 context.Canceled，且不再发起新的连接尝试。
func connectWithRetry(ctx context.Context, base time.Duration, retrySleep func(context.Context, time.Duration) error, try func() error) error {
	var lastErr error
	for attempt := 0; attempt <= maxConnectRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			if err := retrySleep(ctx, base<<(attempt-1)); err != nil {
				return err
			}
		}
		if lastErr = try(); lastErr == nil {
			return nil
		}
		if attempt < maxConnectRetries {
			log.Printf("⚠️  连接数据库失败（第 %d/%d 次尝试），按指数退避重试：%v",
				attempt+1, maxConnectRetries+1, lastErr)
		}
	}
	return lastErr
}

// sleepWithContext 等待 d，但 ctx 取消时立即返回其错误。
// 退避与 ping 共用同一个 ctx：Stop 一旦下达，进程不再有任何「等完再退出」的路径。
func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// openCenterDB 建立中心端 PostgreSQL 连接：先按池参数打开，再带指数退避
// 验证连通性，最后包装为 ent 客户端。
//
// 不能用 ent.Open 代替：它只做 sql.Open（仅解析 DSN）就返回，既无法设置池参数，
// 也感知不到「库还没起来」——进程会带着一个从未成功建立的连接继续启动。
func openCenterDB(ctx context.Context, dsn string, base time.Duration, retrySleep func(context.Context, time.Duration) error) (*ent.Client, error) {
	db, err := openPool("postgres", dsn, centerPoolConfig())
	if err != nil {
		return nil, fmt.Errorf("解析 DATABASE_URL 失败: %w", err)
	}

	err = connectWithRetry(ctx, base, retrySleep, func() error {
		pingCtx, cancel := context.WithTimeout(ctx, dbConnectTimeout)
		defer cancel()
		return db.PingContext(pingCtx)
	})
	if err != nil {
		// 重试已穷尽或被取消：先关闭池，避免进程退出前泄漏连接。
		_ = db.Close()
		return nil, fmt.Errorf("Failed connecting to database（共 %d 次尝试）: %w",
			maxConnectRetries+1, err)
	}

	return ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db))), nil
}

// initDatabase 连接数据库，并在连接成功后按 autoMigrate 决定是否执行迁移。
// 连接失败直接返回错误、不碰 schema：DDL 只能发生在确认可达的库上，
// 否则备机切换时的半迁移状态正是要避免的事故。
//
// env 显式传入而不是内部读环境变量：ENV 可能来自 YAML 配置文件，
// 生产环境的迁移闸门必须看到配置文件里的值，而不是只有进程环境。
func initDatabase(ctx context.Context, dsn string, base time.Duration, retrySleep func(context.Context, time.Duration) error, autoMigrate bool, env string) (*ent.Client, error) {
	client, err := openCenterDB(ctx, dsn, base, retrySleep)
	if err != nil {
		return nil, err
	}

	// 自动迁移（仅显式开启时）
	//
	// 原来按 ENV=development 自动跑，双机热备下这是错的：备机提升为主机后
	// 两个 Center 都可能对同一个库跑 DDL，并发 DDL 会互相锁表，而 Schema.Create
	// 在部分失败时留下半迁移状态。生产必须由发布流程单独跑迁移，
	// 因此改为独立开关 AUTO_MIGRATE，且默认关闭。
	if autoMigrate {
		if env != "development" {
			_ = client.Close()
			return nil, fmt.Errorf("AUTO_MIGRATE 在生产环境被拒绝：请在发布流程中单独执行迁移，" +
				"不要让业务进程跑 DDL")
		}
		if err := client.Schema.Create(context.Background()); err != nil {
			log.Printf("⚠️  Schema migration warning: %v", err)
		}
	}

	return client, nil
}

// configFlag 是 -config 参数：YAML 配置文件路径。
// 优先级高于 CONFIG_FILE 环境变量；两者都为空时纯环境变量启动。
var configFlag = flag.String("config", "", "YAML 配置文件路径（未指定时读取 CONFIG_FILE 环境变量）")

// loadConfig 抽出启动配置装配，便于在测试中验证 -config/CONFIG_FILE 的优先级。
func loadConfig(flagValue string) (*config.Config, error) {
	return config.LoadFromFlag(flagValue, config.RoleCenter)
}

// serviceAction 是 -service 子命令：install|uninstall|status（run 用于进程内托管）。
// 默认只做 dry-run（打印将执行的 sc.exe 命令）；加 -service-exec 才真正调用 sc.exe。
// 默认预演而不是直接装：误敲一次 install 不应改动现场主机。
var serviceAction = flag.String("service", "", "服务管理：install|uninstall|status（默认预演，见 -service-exec）")

// serviceExec 显式开启真实执行。注册/卸载服务需要管理员权限并修改系统状态，
// 必须由运维主动加参数确认，不能成为默认行为。
var serviceExec = flag.Bool("service-exec", false, "为 true 时真正执行 -service 指定的 sc.exe 命令")

// serviceName 是 SCM 里的服务名，同时用于 svc.Run 与安装计划。
const serviceName = "igh-center"

func main() {
	log.Println("🚀 Starting IGH Center Server...")
	flag.Parse()

	if *serviceAction != "" {
		// 服务管理动作处理完立即退出，绝不继续启动服务：运维可能只是想在装服务前
		// 看一眼命令，进程不应因此绑定端口。
		exePath, err := os.Executable()
		if err != nil {
			log.Fatalf("❌ 获取可执行文件路径失败: %v", err)
		}
		if *serviceExec {
			err = app.ExecuteServiceAction(os.Stdout, *serviceAction, serviceName, exePath)
		} else {
			err = app.DryRunService(os.Stdout, *serviceAction, serviceName, exePath)
		}
		if err != nil {
			log.Fatalf("❌ %v", err)
		}
		return
	}

	cfg, err := loadConfig(*configFlag)
	if err != nil {
		// 配置非法必须启动即退出：带病运行会绑定端口并对外提供半残服务。
		log.Fatalf("❌ 配置加载失败: %v", err)
	}
	// 启动日志从 run 内输出：日志落盘在 run 开头装配，配置来源这一行
	// 必须写进当天文件，服务模式下才看得到。

	// 信号 → ctx。服务模式下由 SCM 的 Stop 取消同一个 ctx，
	// 本地进程与服务的停机路径不会分叉。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 由 SCM 拉起时进入服务托管；普通前台启动 handled=false，走原路径。
	if handled, svcErr := app.RunAsService(serviceName, func(runCtx context.Context) error {
		return run(runCtx, cfg)
	}); handled {
		if svcErr != nil {
			log.Printf("❌ 服务模式退出: %v", svcErr)
			logging.Close()
			os.Exit(1)
		}
		log.Println("✅ Server stopped")
		logging.Close()
		return
	}

	if err := run(ctx, cfg); err != nil {
		// 不能 log.Fatalf：直接 os.Exit 会在文件日志关闭前丢掉了关闭动作；
		// 显式关闭后再退出，保证失败原因落盘。
		log.Printf("❌ %v", err)
		logging.Close()
		os.Exit(1)
	}

	log.Println("✅ Server stopped")
	logging.Close()
}

// run 完成中心端的初始化，并阻塞到 ctx 取消或启动失败。
//
// 从 main 中抽出：Windows 服务化的前提是「整个运行期可由一个 ctx 结束」。
// 本函数不注册服务、不读信号，普通进程即可验证初始化顺序、资源释放与
// 优雅停机；SCM 集成留给下一批。
func run(ctx context.Context, cfg *config.Config) error {
	// 服务模式（Windows SCM）下 stdout 不可见，现场没有任何可留存的日志。
	// 配置了 CENTER_LOG_FILE 目录时，标准库日志同时写 stdout 与按天文件；
	// 未配置时保持仅 stdout，开发行为不变。必须放在任何运行期日志之前，
	// 目录不可用时按启动失败处理，而不是跑起来后静默丢日志。
	logCloser, err := logging.Setup(cfg.LogFile, "center")
	if err != nil {
		return fmt.Errorf("CENTER_LOG_FILE 初始化失败: %w", err)
	}
	// 不在这里 defer Close：run 返回后 main 还要打印启动失败原因或
	// "Server stopped"，提前关闭会让这些最后日志丢失。main 在写完后调用
	// logging.Close()；logCloser 仅用于确认已启用（保留返回值语义）。
	_ = logCloser

	// 启动日志只打印来源（路径/环境变量），绝不打印密钥值。
	log.Printf("🔧 配置来源: %s", cfg.Source)

	// LDAP/AD 预留（NFR-016）：配置已填但不生效，必须在启动时说明，
	// 否则现场会以为已接入目录服务，直到有人用域账号登录失败。
	if cfg.LDAPURL != "" {
		log.Println("⚠️  已配置 LDAP_URL，但 LDAP/AD 认证尚未实现（NFR-016 预留），登录仍使用本地账号")
	}

	// OpenTelemetry（NFR-036）：只认标准 OTEL_EXPORTER_OTLP_* 环境变量；
	// 未配置时 Init 返回 no-op，不产生任何上报或后台协程。
	otelShutdown, err := telemetry.Init(ctx, telemetry.Config{
		ServiceName: "igh-center",
		Environment: cfg.Env,
	})
	if err != nil {
		log.Printf("⚠️  OpenTelemetry 初始化失败，继续以无遥测模式运行: %v", err)
	} else {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			if err := otelShutdown(shutdownCtx); err != nil {
				log.Printf("⚠️  OpenTelemetry 关闭失败: %v", err)
			}
		}()
	}

	// 连接数据库（含连接池与指数退避重试）。
	// 连接失败即返回错误（由 main 转成非零退出码）；AUTO_MIGRATE 的 DDL
	// 严格排在建连成功之后。
	client, err := initDatabase(ctx, cfg.DatabaseURL, connectRetryBase, sleepWithContext,
		cfg.AutoMigrate, cfg.Env)
	if err != nil {
		return err
	}
	// run 返回即关闭连接池。app.Serve 会先在途请求收尾，因此这里不会
	// 在仍有请求访问数据库时把连接池关掉。
	defer client.Close()

	log.Println("✅ Database connected")

	// JWT_SECRET 在生产环境必须显式配置且不得使用默认值：双机热备下两台 Center
	// 必须用同一个密钥，否则切换后所有 Edge 立刻 401，而 401 不计重试 ——
	// 上传静默停止而 /health 仍返回 ok，是最难排查的一类故障。
	// 默认值在这里不是「方便本地启动」，而是「生产上必然出错」，故直接拒启。
	jwtSecret := cfg.JWTSecret
	if cfg.Env != "development" && jwtSecret == config.DefaultCenterJWTSecret {
		return fmt.Errorf("生产环境必须设置 JWT_SECRET（当前为默认值）。" +
			"主备两台 Center 必须使用同一密钥，否则设备凭证全部失效")
	}

	// 端口默认 8201（避开 V5 的中心 8101 与边端 8080），可被 PORT / YAML 覆盖。
	// 取值合法性已在 config.Validate 中校验。
	port := cfg.Port

	// 可信代理、设备凭证有效期与前端目录同样交给配置来源决定：
	// 否则 YAML 里的这三个键会变成「写了但不生效」的摆设。
	srv := server.NewCenterServer(client, jwtSecret, port,
		server.WithTrustedProxies(cfg.TrustedProxies),
		server.WithEdgeTokenTTL(cfg.EdgeTokenTTL),
		server.WithUIDir(cfg.UIDir),
		server.WithOTADir(cfg.OTADir),
		server.WithTLS(cfg.TLSCertFile, cfg.TLSKeyFile),
		server.WithDeprecatedRoutes(cfg.DeprecatedRoutes),
	)

	// 审计保留期清理：只在真实进程里显式启动。
	// NewCenterServer 刻意不自动起 ticker —— 测试会大量装配生产路由，
	// 构造即启动会让每条用例都带一个后台写库 goroutine。
	retentionCtx, stopRetention := context.WithCancel(ctx)
	defer stopRetention()
	srv.StartAuditRetention(retentionCtx, server.AuditRetentionFromEnv())

	// 配置热更新（NFR-073 / NFR-074）。
	//
	// 中心端没有可在线生效的业务字段：端口、数据库连接、密钥都要求重启。
	// Watcher 仍会记录变更键名与内容哈希到审计（config.reload），
	// 让「谁在什么时候改了配置」有据可查。
	config.NewWatcher(config.ResolvePath(*configFlag), config.RoleCenter, cfg,
		config.DefaultWatchInterval,
		func(_, _ *config.Config, applied, needRestart []string, hash string) {
			srv.RecordConfigReload(hash, applied, needRestart)
		}).Start(ctx)
	if config.ResolvePath(*configFlag) != "" {
		log.Printf("👀 配置热更新已启用：每 %s 检查一次配置文件", config.DefaultWatchInterval)
	}

	log.Printf("✅ Center server started on port %d", port)
	log.Println("📖 API endpoints:")
	log.Printf("   - Health: http://localhost:%d/health", port)
	log.Printf("   - Login:  POST http://localhost:%d/v1/login", port)
	log.Printf("   - Lots:   http://localhost:%d/v1/lots", port)

	// 启动并在 ctx 取消时优雅关闭。Start 的错误（如端口占用）原样返回，
	// 不再由 goroutine 里的 log.Fatalf 直接杀进程 —— 那样 defer 不会执行。
	return app.Serve(ctx, srv, shutdownTimeout)
}
