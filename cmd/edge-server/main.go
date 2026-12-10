package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/yourusername/igh-silkroad/internal/app"
	"github.com/yourusername/igh-silkroad/internal/config"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	enthook "github.com/yourusername/igh-silkroad/internal/database/ent/hook"
	"github.com/yourusername/igh-silkroad/internal/edge/ota"
	"github.com/yourusername/igh-silkroad/internal/edge/plc"
	"github.com/yourusername/igh-silkroad/internal/edge/printer"
	"github.com/yourusername/igh-silkroad/internal/edge/retention"
	"github.com/yourusername/igh-silkroad/internal/edge/sorting"
	"github.com/yourusername/igh-silkroad/internal/logging"
	"github.com/yourusername/igh-silkroad/internal/server"
	"github.com/yourusername/igh-silkroad/internal/service"
	"github.com/yourusername/igh-silkroad/internal/sync/edge"
	"github.com/yourusername/igh-silkroad/internal/telemetry"
	"github.com/yourusername/igh-silkroad/internal/version"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"
)

// shutdownTimeout 限制优雅关闭的时长，与中心端保持一致。
const shutdownTimeout = 5 * time.Second

// configFlag 是 -config 参数：YAML 配置文件路径。
// 优先级高于 CONFIG_FILE 环境变量；两者都为空时纯环境变量启动。
var configFlag = flag.String("config", "", "YAML 配置文件路径（未指定时读取 CONFIG_FILE 环境变量）")

// loadConfig 抽出启动配置装配，便于在测试中验证 -config/CONFIG_FILE 的优先级。
func loadConfig(flagValue string) (*config.Config, error) {
	return config.LoadFromFlag(flagValue, config.RoleEdge)
}

// dataDirForDatabasePath 从 DATABASE_PATH 推出密码等本地文件的落盘目录。
//
// DATABASE_PATH 直接交给 sql.Open("sqlite", ...)，modernc 驱动既接受普通文件
// 路径，也接受 SQLite URI：file: 前缀与 ? 之后的驱动参数（如 _pragma=...）。
// 直接 filepath.Dir 原始串会把 "file:edge.db?_pragma=..." 解析成名为 "file:"
// 的目录，密码文件就会写到错误位置。因此先剥掉 file: 前缀和查询串再取目录。
//
// 内存库没有可落盘的目录，返回空串；调用方据此提示改用 reset-password，
// 而不是静默生成一个永远不会被看到的密码。
func dataDirForDatabasePath(dbPath string) string {
	p := strings.TrimSpace(dbPath)

	// 驱动解析 DSN 时同样先找 '?'（无论有没有 file: 前缀），所以查询串
	// 必须无条件剥掉，否则目录名会带着参数一起被当成路径。
	query := ""
	if i := strings.IndexByte(p, '?'); i >= 0 {
		query = p[i+1:]
		p = p[:i]
	}
	p = strings.TrimPrefix(p, "file:")

	// file::memory:?cache=shared 剥离后是 ":memory:"，
	// 与裸 :memory: 一样没有任何磁盘目录。
	// 命名内存库（file:memdb1?mode=memory&cache=shared）文件名不是 :memory:，
	// 只能靠查询串里的 mode=memory 判断；否则会把密码写进当前目录。
	if p == "" || p == ":memory:" || hasMemoryMode(query) {
		return ""
	}
	return filepath.Dir(p)
}

// hasMemoryMode 判断 SQLite URI 查询串是否显式声明了 mode=memory。
func hasMemoryMode(query string) bool {
	for _, part := range strings.Split(query, "&") {
		if strings.TrimSpace(part) == "mode=memory" {
			return true
		}
	}
	return false
}

// serviceAction 是 -service 子命令：install|uninstall|status|run。
// 默认只做 dry-run（打印将执行的 sc.exe 命令）；加 -service-exec 才真正调用 sc.exe。
// 默认预演而不是直接装：误敲一次 install 不应改动现场主机。
var serviceAction = flag.String("service", "", "服务管理：install|uninstall|status（默认预演，见 -service-exec）")

// serviceExec 显式开启真实执行。注册/卸载服务需要管理员权限并修改系统状态，
// 必须由运维主动加参数确认，不能成为默认行为。
var serviceExec = flag.Bool("service-exec", false, "为 true 时真正执行 -service 指定的 sc.exe 命令")

// serviceName 是 SCM 里的服务名，同时用于 svc.Run 与安装计划。
const serviceName = "igh-edge"

func main() {
	log.Println("🚀 Starting IGH Edge Server...")
	flag.Parse()

	if *serviceAction != "" {
		// 服务管理动作处理完立即退出，绝不继续启动服务：运维可能只是想在装服务前
		// 看一眼命令，进程不应因此打开 SQLite、绑定端口。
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
		// 不能 log.Fatalf：它直接 os.Exit，最后这条错误会在文件日志关闭
		// 之前写出但来不及关闭；显式关闭后再退出，保证失败原因落盘。
		log.Printf("❌ %v", err)
		logging.Close()
		os.Exit(1)
	}

	log.Println("✅ Edge server stopped")
	logging.Close()
}

// run 完成边端初始化并阻塞到 ctx 取消或启动失败。
//
// 从 main 中抽出：Windows 服务化的前提是「整个运行期可由一个 ctx 结束」。
// 本函数不注册服务、不读信号，普通进程即可验证初始化顺序、资源释放与
// 优雅停机；SCM 集成留给下一批。
func run(ctx context.Context, cfg *config.Config) error {
	// 服务模式（Windows SCM）下 stdout 不可见，现场没有任何可留存的日志。
	// 配置了 EDGE_LOG_FILE 目录时，标准库日志同时写 stdout 与按天文件；
	// 未配置时保持仅 stdout，开发行为不变。必须放在任何运行期日志之前，
	// 目录不可用时按启动失败处理，而不是跑起来后静默丢日志。
	logCloser, err := logging.Setup(cfg.LogFile, "edge")
	if err != nil {
		return fmt.Errorf("EDGE_LOG_FILE 初始化失败: %w", err)
	}
	// 不在这里 defer Close：run 返回后 main 还要打印启动失败原因或
	// "Server stopped"，提前关闭会让这些最后日志丢失。main 在写完后调用
	// logging.Close()；logCloser 仅用于确认已启用（保留返回值语义）。
	_ = logCloser

	// 启动日志只打印来源（路径/环境变量），绝不打印密钥值。
	log.Printf("🔧 配置来源: %s", cfg.Source)

	// OpenTelemetry（NFR-036）：只认标准 OTEL_EXPORTER_OTLP_* 环境变量；
	// 未配置时 Init 返回 no-op，不产生任何上报或后台协程。
	otelShutdown, err := telemetry.Init(ctx, telemetry.Config{
		ServiceName: "igh-edge",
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
		return fmt.Errorf("生产环境必须设置 JWT_SECRET（当前为默认值）。" +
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
		return fmt.Errorf("CENTER_TOKEN 未配置：无法向 Center 上传。" +
			"请先用 POST /v1/edges/:code/token 获取凭证后再启动")
	}

	// 兜底重试间隔，实时上传由业务操作触发。
	// 非正/无法解析的取值已在 config.Load 中被拒绝，不会走到 time.NewTicker 的 panic。
	syncInterval := cfg.SyncInterval

	// 登录来源白名单（EDGE-065）。非法 CIDR 已在 config.Load 阶段拒绝，
	// 这里再解析一次拿到强类型前缀；错误仍按启动失败处理，避免带病运行。
	loginPrefixes, err := cfg.LoginAllowedPrefixes()
	if err != nil {
		return fmt.Errorf("登录 IP 白名单解析失败: %w", err)
	}
	switch {
	case len(loginPrefixes) == 0 && env == "development":
		log.Println("🔓 登录 IP 白名单未配置（开发模式，不限制来源）")
	case len(loginPrefixes) == 0:
		// 生产漏配不拒绝启动（可能是由代理统一做来源限制），但必须显眼：
		// 没有白名单时，任何能访问该端口的机器都能尝试登录工位账号。
		log.Println("🚨 高危：生产环境未配置 EDGE_LOGIN_ALLOWED_CIDRS，登录接口对任意来源开放")
	default:
		log.Printf("🔒 登录来源限制已启用: %d 个 CIDR", len(loginPrefixes))
	}

	// 连接SQLite数据库
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return fmt.Errorf("Failed opening connection to sqlite: %w", err)
	}

	// 启用外键约束。失败时显式关闭刚打开的连接：此时 ent 客户端还没建立，
	// 没有 defer 能兜住它。
	if _, err := db.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		_ = db.Close()
		return fmt.Errorf("Failed to enable foreign keys: %w", err)
	}

	// 创建Ent客户端
	drv := entsql.OpenDB(dialect.SQLite, db)
	client := ent.NewClient(ent.Driver(drv))
	// run 返回即关闭连接池；app.Serve 会先等在途请求收尾。
	defer client.Close()

	// 脏标记：业务字段被修改时自动把记录重置为待同步。
	// 必须挂在 Edge 侧 —— Center 不采集数据，置脏没有消费者。
	client.Use(enthook.NewDirtyMarker())

	log.Println("✅ Database connected:", dbPath)

	// 自动迁移schema
	if err := client.Schema.Create(ctx); err != nil {
		log.Printf("⚠️  Schema migration warning: %v", err)
	}

	// 首次启动初始化本地管理员。
	//
	// 边端不向 Center 同步账号：账号在本机独立存在，离线时也必须能登录。
	// 初始化只在 users 表为空时生效，二次启动不新增、不覆盖。
	// 密码来源仅两处：EDGE_ADMIN_PASSWORD，或 service 用 crypto/rand 生成；
	// 仓库里没有任何写死的边端默认密码。
	//
	// 自动生成的密码写入数据库同目录的 initial-admin-password.txt，而不是打印
	// 到日志：边端常以 Windows 服务运行，控制台不可见，日志又可能被采集器吞掉。
	bootstrap, err := service.EnsureBootstrapAdmin(ctx, client, service.BootstrapAdminConfig{
		Username: cfg.EdgeAdminUsername,
		Password: cfg.EdgeAdminPassword,
		Disabled: cfg.EdgeBootstrapDisable,
		// DATABASE_PATH 可能是 file: URI 或带 ?_pragma 参数，不能直接取 Dir。
		DataDir: dataDirForDatabasePath(dbPath),
	})
	if err != nil {
		// 配置错误或建号失败都应启动即退出：静默继续会让现场面对一个
		// 「服务在跑但没人能登录」的边端，比启动失败更难排查。
		return fmt.Errorf("初始管理员初始化失败: %w", err)
	}
	switch {
	case bootstrap.Skipped && bootstrap.UserCount == 0:
		log.Println("🚨 高危：EDGE_BOOTSTRAP_DISABLE=1 且本地没有任何账号。" +
			"所有工位写接口将返回 401；请用 cmd/edge-user 预置账号后再投入生产。")
	case bootstrap.Created && bootstrap.GeneratedPassword != "":
		log.Printf("⚠️  首次启动已创建边端管理员 %q。", bootstrap.Username)
		// 只打印路径，绝不打印密码：日志会进采集器、会被转发、会长期留存。
		switch {
		case bootstrap.PasswordFileWritten:
			log.Printf("⚠️  一次性临时密码已写入（仅此一份）：%s", bootstrap.PasswordFilePath)
			log.Println("⚠️  读取并转存密码后请立即删除该文件；" +
				"生产必须修改初始密码：用 cmd/edge-user reset-password 重置，" +
				"不要沿用随机生成的初始值。")
		case bootstrap.PasswordFilePath == "":
			// 内存库等没有磁盘目录的情形：密码既没落盘也不能进日志，
			// 只能明确告诉运维改用 reset-password，而不是留一个「密码在哪」的谜。
			log.Println("⚠️  无法落盘初始密码（DATABASE_PATH 没有文件目录）；" +
				"本次生成的密码不会出现在任何日志里。" +
				"请用 cmd/edge-user reset-password 重置管理员密码。")
		default:
			log.Printf("⚠️  数据目录中已存在 %s，本次未覆盖（其中可能是旧密码）。",
				bootstrap.PasswordFilePath)
			log.Println("⚠️  请用 cmd/edge-user reset-password 重置管理员密码。" +
				"本次生成的初始密码不会出现在任何日志里。")
		}
	case bootstrap.Created:
		log.Printf("⚠️  首次启动已按 EDGE_ADMIN_USERNAME/EDGE_ADMIN_PASSWORD 创建边端管理员 %q。", bootstrap.Username)
		log.Println("⚠️  生产必须修改该初始密码：用 cmd/edge-user reset-password 重置。" +
			"EDGE_ADMIN_PASSWORD 只用于首次建号，改密码后请从环境配置中移除。")
	}

	// 创建Edge服务器
	edgeServer := server.NewEdgeServer(client, edgeID, centerURL, jwtSecret, centerToken, port, loginPrefixes...)
	// HTTPS 服务端（NFR-015）：证书成对性已在 config.Validate 校验。
	edgeServer.SetTLS(cfg.TLSCertFile, cfg.TLSKeyFile)
	// 废弃 API 标记（NFR-052）：空清单时无任何开销。
	edgeServer.SetDeprecatedRoutes(cfg.DeprecatedRoutes)

	// 同步调度器（网络故障后的兜底重试）。
	//
	// 直接用 run 的 ctx：ctx 取消时在途上传立即中止，defer Stop 再等调度
	// goroutine 退出 —— 保证 client.Close 之前没有仍在写库的上传。
	scheduler := edge.NewScheduler(edgeServer.Uploader(), syncInterval)
	scheduler.Start(ctx)
	defer scheduler.Stop()

	// PLC 采集（EDGE-001 ~ EDGE-006）。
	//
	// 未配置 EDGE_PLC_FILE 时不启动采集：没接 PLC 的边端不该凭空建立
	// 连接并在日志里刷连接失败。配置文件写坏则启动即失败——带病采集
	// 会让现场以为"数据在来，只是慢"。
	// alarmSvc 在块外声明：告警 Webhook 支持热更新（NFR-073），
	// 未启用 PLC 时为 nil，热更新回调据此判断是否可应用。
	var alarmSvc *service.AlarmService
	if cfg.EdgePLCFile != "" {
		plcFile, err := plc.LoadFile(cfg.EdgePLCFile)
		if err != nil {
			return fmt.Errorf("PLC 配置加载失败: %w", err)
		}
		queue := plc.NewQueue(plcFile.QueueSize)
		engine, err := plc.NewEngine(plcFile.Rules)
		if err != nil {
			return fmt.Errorf("PLC 规则加载失败: %w", err)
		}

		// 规则动作队列（EDGE-014 / ADR-16）。
		//
		// 规则求值在采集 goroutine 里，不能在里面做数据库写入；
		// 有界队列 + 非阻塞投递保证采集不被业务写库拖住。队列满说明
		// 动作持续堆积（一般是数据库卡了），丢弃是显式的并被记录。
		bizActions := make(chan plc.Action, 64)
		go func() {
			doffingSvc := service.NewDoffingService(client)
			alarmSvc = service.NewAlarmServiceWithWebhook(client, cfg.AlarmWebhook)
			for {
				select {
				case <-ctx.Done():
					return
				case act := <-bizActions:
					if act.Action == nil {
						continue
					}
					switch act.Action.Type {
					case plc.ActionDoffing:
						// 只有条件成立才建单；解除不撤销已创建的落纱。
						if !act.Active {
							continue
						}
						d, err := doffingSvc.TriggerAutomaticDoffing(ctx,
							act.Action.LineNumber, act.Action.LotNumber, act.Action.Position)
						if err != nil {
							log.Printf("⚠️  自动落纱失败 rule=%s line=%s pos=%d: %v",
								act.Rule, act.Action.LineNumber, act.Action.Position, err)
							continue
						}
						log.Printf("⚙️  自动落纱已创建 rule=%s doffing=%s line=%s pos=%d",
							act.Rule, d.ID, act.Action.LineNumber, act.Action.Position)
					case plc.ActionAlarm:
						// 成立即触发、解除即解决：同一规则的活跃告警只会有一条。
						if act.Active {
							a, err := alarmSvc.Fire(ctx, act.Rule, act.Device, act.Point,
								act.Action.Level, act.Message, act.Observed)
							if err != nil {
								log.Printf("⚠️  告警生成失败 rule=%s: %v", act.Rule, err)
								continue
							}
							log.Printf("🔔 告警触发 rule=%s level=%s alarm=%s value=%v",
								act.Rule, a.Level, a.ID, act.Observed)
							continue
						}
						resolved, err := alarmSvc.Resolve(ctx, act.Rule, act.Device, act.Point)
						if err != nil {
							log.Printf("⚠️  告警解除失败 rule=%s: %v", act.Rule, err)
							continue
						}
						if resolved {
							log.Printf("✅ 告警解除 rule=%s", act.Rule)
						}
					}
				}
			}
		}()

		mgr, err := plc.NewManager(plcFile.Devices, plc.Options{
			OnEvent: func(ev plc.Event) {
				queue.Push(ev)
				// 规则只依赖本次快照；动作打到日志，带业务绑定的再投递到
				// 动作队列。落纱只在成立时建单，告警的解除也需要投递。
				for _, act := range engine.Evaluate(ev.Device, ev.Values) {
					log.Printf("⚙️  PLC 规则触发 %s device=%s point=%s active=%v value=%v %s",
						act.Rule, act.Device, act.Point, act.Active, act.Observed, act.Message)
					if act.Action == nil {
						continue
					}
					if act.Action.Type == plc.ActionDoffing && !act.Active {
						continue
					}
					select {
					case bizActions <- act:
					default:
						log.Printf("⚠️  规则动作队列已满，丢弃 rule=%s type=%s active=%v",
							act.Rule, act.Action.Type, act.Active)
					}
				}
			},
			OnConnect: func(device string, err error) {
				if err != nil {
					log.Printf("⚠️  PLC %s 连接失败（将按指数退避重试）: %v", device, err)
					return
				}
				log.Printf("🔌 PLC %s 已连接", device)
			},
		})
		if err != nil {
			return fmt.Errorf("PLC 采集初始化失败: %w", err)
		}

		// 队列消费者：当前只做计数与日志。业务动作（落筒/称重等）由
		// 各工位 handler 触发，避免同一条 PLC 事件产生两份业务事实。
		go queue.Run(ctx, func(ev plc.Event) error {
			if len(ev.Changed) > 0 {
				log.Printf("📈 PLC %s/%s 变化 %v", ev.Device, ev.Group, ev.Changed)
			}
			return nil
		})

		mgr.Start(ctx)
		defer func() {
			mgr.Stop()
			queue.Close()
		}()
		edgeServer.AttachPLC(mgr, queue)
		log.Printf("🏭 PLC 采集已启用: %d 台设备, %d 条规则",
			len(plcFile.Devices), len(plcFile.Rules))
	}

	// 标签打印（EDGE-040 ~ EDGE-043）。
	//
	// 未配置 EDGE_PRINTER_FILE 时不打印：人工贴标的工位不该因为没配打印机
	// 而报错。文件配了但读不了或写错，启动即失败——静默降级会让人以为
	// 标签已经打出来了。
	if cfg.EdgePrinterFile != "" {
		pFile, err := printer.LoadFile(cfg.EdgePrinterFile)
		if err != nil {
			return fmt.Errorf("打印机配置加载失败: %w", err)
		}
		printerMgr, err := printer.NewManager(pFile)
		if err != nil {
			return fmt.Errorf("打印机初始化失败: %w", err)
		}
		edgeServer.AttachPrinter(printerMgr)
		defer printerMgr.Close()
		log.Printf("🖨️  标签打印已启用: %d 台打印机, %d 个模板",
			len(pFile.Printers), len(pFile.Templates))
	}

	// 自动分拣决策（EDGE-022）。
	//
	// 未配置 EDGE_SORTING_FILE 时不启用：人工分拣的工位不需要分区决策。
	// 配置写错（分区重复、等级跨区）启动即失败——决策错了比没有更危险。
	if cfg.EdgeSortingFile != "" {
		sortingFile, err := sorting.LoadFile(cfg.EdgeSortingFile)
		if err != nil {
			return fmt.Errorf("分拣配置加载失败: %w", err)
		}
		sortingSvc, err := sorting.NewService(sortingFile)
		if err != nil {
			return fmt.Errorf("分拣决策初始化失败: %w", err)
		}
		edgeServer.AttachSorting(sortingSvc)
		log.Printf("🧭 自动分拣决策已启用: %d 个分区", len(sortingSvc.Zones()))
	}

	// 分类型保留期与自动清理（EDGE-053/054）。
	//
	// 未配置 EDGE_RETENTION_FILE 时不清理：保留策略属于现场运维决策，
	// 默认自动删数据比不删更危险。配置写错启动即失败。
	if cfg.EdgeRetentionFile != "" {
		retFile, err := retention.LoadFile(cfg.EdgeRetentionFile)
		if err != nil {
			return fmt.Errorf("保留期配置加载失败: %w", err)
		}
		retMgr, err := retention.NewManager(db, retFile)
		if err != nil {
			return fmt.Errorf("保留期清理初始化失败: %w", err)
		}
		retMgr.Start(ctx)
		log.Printf("🧹 保留期清理已启用（默认 %d 天，只删已同步记录）", retFile.DefaultDays)
	}

	// 边端更新（ADR-22 / EDGE-080 ~ EDGE-096）。
	//
	// 始终启用：是否更新由中心的更新任务决定，边端只是周期性询问。
	// 没有任务时每次只发一个轻量 GET，不会产生副作用。版本包默认落在
	// 数据库同目录的 ota 下（OTA_DIR 可覆盖），重启后仍能查到。
	otaDir := strings.TrimSpace(cfg.OTADir)
	if otaDir == "" {
		if dataDir := dataDirForDatabasePath(dbPath); dataDir != "" {
			otaDir = filepath.Join(dataDir, "ota")
		} else {
			otaDir = "ota"
		}
	}
	otaChecker, err := ota.New(ota.Config{
		CenterURL:      centerURL,
		EdgeCode:       edgeID,
		Token:          centerToken,
		Dir:            otaDir,
		Hook:           cfg.OTAHook,
		RollbackHook:   cfg.OTARollbackHook,
		PublicKey:      cfg.OTAPublicKey,
		CurrentVersion: version.Version,
		Interval:       syncInterval,
		// 安装前排空在途写请求、失败后恢复（EDGE-085）。
		Drain:  edgeServer.Drain,
		Resume: edgeServer.Resume,
	})
	if err != nil {
		return fmt.Errorf("OTA 检查初始化失败: %w", err)
	}
	edgeServer.AttachOTA(otaChecker)
	otaChecker.Start(ctx)
	signNote := "仅 SHA256"
	if cfg.OTAPublicKey != "" {
		signNote = "SHA256 + Ed25519 签名"
	}
	switch {
	case cfg.OTAHook == "":
		log.Printf("⬆️  更新检查已启用: 目录 %s, 当前版本 %s（%s；未配置 OTA_HOOK，只下载校验）",
			otaDir, version.Version, signNote)
	default:
		log.Printf("⬆️  更新检查已启用: 目录 %s, 当前版本 %s（%s；校验通过后排空写请求并执行 OTA_HOOK）",
			otaDir, version.Version, signNote)
	}
	if cfg.OTARollbackHook != "" {
		log.Println("↩️  已配置 OTA_ROLLBACK_HOOK：安装失败时自动执行回滚命令")
	}

	// 配置热更新（NFR-073 / HA-012）。
	//
	// 只对无需重建组件的字段生效：登录 IP 白名单与告警 Webhook。
	// 其余键记录为「需重启」，绝不静默丢弃；变更键名随日志与审计输出（NFR-074）。
	// 纯环境变量启动时 cfgPath 为空，Watcher 是空操作。
	watcher := config.NewWatcher(config.ResolvePath(*configFlag), config.RoleEdge, cfg,
		config.DefaultWatchInterval, nil,
		config.WithHotApply(func(prev, next *config.Config) []string {
			var applied []string

			if !slices.Equal(prev.EdgeLoginAllowedCIDRs, next.EdgeLoginAllowedCIDRs) {
				prefixes, err := next.LoginAllowedPrefixes()
				if err != nil {
					log.Printf("⚠️  热更新登录白名单失败（保留旧值）: %v", err)
				} else {
					edgeServer.SetLoginAllowedPrefixes(prefixes)
					applied = append(applied, "EDGE_LOGIN_ALLOWED_CIDRS")
				}
			}

			if prev.AlarmWebhook != next.AlarmWebhook {
				if alarmSvc != nil {
					alarmSvc.SetWebhook(next.AlarmWebhook)
					applied = append(applied, "ALARM_WEBHOOK")
				} else {
					log.Println("⚠️  ALARM_WEBHOOK 已变更，但本边端未启用 PLC 采集，该值不会生效")
				}
			}
			return applied
		}))
	watcher.Start(ctx)
	if config.ResolvePath(*configFlag) != "" {
		log.Printf("👀 配置热更新已启用：每 %s 检查一次配置文件", config.DefaultWatchInterval)
	}

	log.Printf("✅ Edge server initialized (ID: %s)", edgeID)
	log.Printf("🔄 兜底同步间隔: %s", syncInterval)
	log.Println("📖 API endpoints:")
	log.Printf("   - Health: http://localhost:%d/health", port)
	log.Printf("   - Doffing: POST http://localhost:%d/v1/doffing", port)
	log.Printf("   - Bobbins: http://localhost:%d/v1/bobbins", port)

	// 启动并在 ctx 取消时优雅关闭。Start 的错误（如端口占用）原样返回，
	// 不再由 goroutine 里的 log.Fatalf 直接杀进程 —— 那样 defer 不会执行。
	return app.Serve(ctx, edgeServer, shutdownTimeout)
}
