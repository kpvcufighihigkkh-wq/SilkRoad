package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/api"
	centerv1 "github.com/yourusername/igh-silkroad/api/center/v1"
	"github.com/yourusername/igh-silkroad/api/middleware"
	"github.com/yourusername/igh-silkroad/internal/auth"
	"github.com/yourusername/igh-silkroad/internal/config"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/realtime"
	"github.com/yourusername/igh-silkroad/internal/service"
	"github.com/yourusername/igh-silkroad/internal/sync/center"
	"github.com/yourusername/igh-silkroad/internal/sync/models"
	"github.com/yourusername/igh-silkroad/internal/telemetry"
)

// CenterServer 中心端HTTP服务器
type CenterServer struct {
	router        *gin.Engine
	server        *http.Server
	client        *ent.Client
	jwtAuth       *middleware.JWTAuth
	uploadHandler *center.UploadHandler
	dataProvider  *center.BaseDataProvider
	userService   *service.UserService
	// authenticator 是中心端登录认证链（NFR-016）。当前只注册本地账号；
	// 接入 LDAP/AD 时在这里注册新提供者，handler 不需要改。
	authenticator *auth.Registry
	edgeService   *service.EdgeService
	auditService  *service.AuditService
	// otaService 版本包与下发任务（ADR-22）。
	otaService *service.OTAService
	// hub 是 WebSocket 实时推送中心（ADR-13）。
	hub *realtime.Hub
	// TLS 证书路径（NFR-015）；两者都非空时以 HTTPS 提供服务。
	tlsCertFile string
	tlsKeyFile  string
	// haWritable 是读写模式开关（ADR-19）：true=RW（默认），false=RO。
	// 由 SilkGuard 通过 /internal/ha/* 控制；单机部署始终为 true。
	haWritable atomic.Bool
}

// applyTrustedProxies 用环境变量配置 Gin 的可信代理。
//
// 必须只信任反向代理那一层：全信任（默认的 0.0.0.0/0）会让攻击者用
// X-Forwarded-For 冒充任意 IP；设为 nil 则会让 ClientIP() 恒返回代理自身的
// IP，使基于 IP 的设备识别失效。两种情况都会破坏上传接口的鉴权。
//
// 配置外部化后 main 会把 YAML/env 合成好的值通过 WithTrustedProxies 传入；
// 本函数保留「直接读环境变量」的路径，供未注入配置的调用方（测试）使用。
func applyTrustedProxies(router *gin.Engine) error {
	return applyTrustedProxiesValue(router, trustedProxiesFromEnv())
}

func trustedProxiesFromEnv() string {
	raw := os.Getenv("TRUSTED_PROXIES")
	if raw == "" {
		// 未配置时不信任任何代理，只信本机回环
		raw = "127.0.0.1/32,::1/128"
	}
	return raw
}

func applyTrustedProxiesValue(router *gin.Engine, raw string) error {
	proxies := make([]string, 0, 4)
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			proxies = append(proxies, p)
		}
	}

	return router.SetTrustedProxies(proxies)
}

// edgeTokenTTLFromEnv 读取 EDGE_TOKEN_TTL，任何非法取值都回退到默认值。
//
// 必须同时校验解析错误与取值本身：time.ParseDuration("0") / "-1h" 都返回
// err == nil，但非正的有效期会让签发出的凭证立即过期 —— 设备永久 401，
// 而 401 不计重试，记录会静默停在 pending。
func edgeTokenTTLFromEnv() time.Duration {
	raw := os.Getenv("EDGE_TOKEN_TTL")
	if raw == "" {
		return middleware.DefaultEdgeTokenTTL
	}

	ttl, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		log.Printf("⚠️  EDGE_TOKEN_TTL 解析失败 (%v)，回退到 %s", err, middleware.DefaultEdgeTokenTTL)
		return middleware.DefaultEdgeTokenTTL
	case ttl <= 0:
		log.Printf("⚠️  EDGE_TOKEN_TTL 必须为正数 (得到 %s)，回退到 %s", ttl, middleware.DefaultEdgeTokenTTL)
		return middleware.DefaultEdgeTokenTTL
	default:
		return ttl
	}
}

// CenterOption 向 NewCenterServer 注入配置外部化后的值。
// 零值（未注入）时沿用原有的「读环境变量 + 内置默认值」行为，现有调用方无需改动。
type CenterOption func(*centerOptions)

type centerOptions struct {
	trustedProxies string
	edgeTokenTTL   time.Duration
	uiDir          string
	otaDir         string
	tlsCertFile    string
	tlsKeyFile     string
	// deprecatedRoutes 是已公告废弃的 API 路由（NFR-052），空表示没有。
	deprecatedRoutes []config.DeprecatedRoute
}

// WithTrustedProxies 注入可信代理列表（逗号分隔的 CIDR/IP）。
func WithTrustedProxies(raw string) CenterOption {
	return func(o *centerOptions) { o.trustedProxies = raw }
}

// WithEdgeTokenTTL 注入设备凭证有效期。
func WithEdgeTokenTTL(ttl time.Duration) CenterOption {
	return func(o *centerOptions) { o.edgeTokenTTL = ttl }
}

// WithUIDir 注入前端产物目录。
func WithUIDir(dir string) CenterOption {
	return func(o *centerOptions) { o.uiDir = dir }
}

// WithOTADir 注入版本包存储根目录（ADR-22 / CTR-090）。
// 空值时使用工作目录下的 ota：版本包必须落在固定位置，重启后还能查到。
func WithOTADir(dir string) CenterOption {
	return func(o *centerOptions) { o.otaDir = dir }
}

// WithTLS 启用 HTTPS（NFR-015）。两个参数必须同时非空，已由 config.Validate 保证。
func WithTLS(certFile, keyFile string) CenterOption {
	return func(o *centerOptions) {
		o.tlsCertFile = certFile
		o.tlsKeyFile = keyFile
	}
}

// WithDeprecatedRoutes 注入废弃 API 清单（NFR-052）。
// 空清单时中间件直接放行，与未启用该能力完全一致。
func WithDeprecatedRoutes(routes []config.DeprecatedRoute) CenterOption {
	return func(o *centerOptions) { o.deprecatedRoutes = routes }
}

// NewCenterServer 创建中心端服务器
func NewCenterServer(client *ent.Client, jwtSecret string, port int, opts ...CenterOption) *CenterServer {
	var o centerOptions
	for _, opt := range opts {
		opt(&o)
	}

	// 设置Gin模式
	gin.SetMode(gin.ReleaseMode)

	router := gin.New()

	if o.trustedProxies != "" {
		if err := applyTrustedProxiesValue(router, o.trustedProxies); err != nil {
			log.Fatalf("设置可信代理失败: %v", err)
		}
	} else if err := applyTrustedProxies(router); err != nil {
		log.Fatalf("设置可信代理失败: %v", err)
	}

	router.Use(gin.Logger())
	router.Use(gin.Recovery())
	// OpenTelemetry（NFR-036）：未配置 OTLP 端点时为 no-op，不产生上报。
	router.Use(telemetry.GinMiddleware("igh-center"))

	// CORS中间件
	router.Use(func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	})

	// 废弃 API 标记（NFR-052）：只加响应头，不影响状态码与响应体。
	// 必须在路由注册之前挂载 —— Gin 的处理器链在注册时固定。
	router.Use(newDeprecationRegistry(o.deprecatedRoutes).middleware())

	// 健康检查
	//
	// 只回 200 「进程活着」不够用：双机热备下备机的进程同样活着，但它连不上
	// 数据库（副本只读、或主备未切换）时必须让负载均衡把流量挡在外面。
	// 因此这里真查一次库，查不通返回 503 —— 探针的语义是「能提供服务」，
	// 而不是「进程存在」。
	//
	// 查询用一次极轻的 Exist 而不是 SELECT 1：ent 没有暴露原生执行入口，
	// 而 Limit(1).Exist 生成的是带 LIMIT 的 EXISTS，代价与 SELECT 1 同级。
	router.GET("/health", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()

		// 测试会以 nil client 装配路由（见 real_router_test.go），
		// 那种情况下没有可查的库，视为不就绪。
		ready := client != nil
		if ready {
			if _, err := client.User.Query().Limit(1).Exist(ctx); err != nil {
				log.Printf("⚠️  health: 数据库不可用：%v", err)
				ready = false
			}
		}

		body := gin.H{
			"time": time.Now().Format(time.RFC3339),
		}
		status := http.StatusOK
		if ready {
			body["status"] = "ok"
		} else {
			body["status"] = "unavailable"
			status = http.StatusServiceUnavailable
		}

		c.JSON(status, api.Success(body))
	})

	// 设备凭证有效期：优先用注入值（来自 YAML/env 合成后的配置），
	// 未注入时保持原有的环境变量解析。
	edgeTokenTTL := o.edgeTokenTTL
	if edgeTokenTTL <= 0 {
		edgeTokenTTL = edgeTokenTTLFromEnv()
	}

	// JWT认证器
	jwtAuth := middleware.NewJWTAuth(&middleware.JWTConfig{
		SecretKey:          jwtSecret,
		ExpireDuration:     2 * time.Hour,
		RefreshDuration:    24 * time.Hour,
		EdgeExpireDuration: edgeTokenTTL,
	})

	// 同步处理器
	uploadHandler := center.NewUploadHandler(client)
	dataProvider := center.NewBaseDataProvider(client)

	// 实时推送（ADR-13）：上传落地后向看板广播 data.applied。
	hub := realtime.NewHub()
	uploadHandler.SetPublisher(hub.Broadcast)

	// 用户服务（用于登录验证）
	userService := service.NewUserService(client)

	// 认证链（NFR-016）：目前只有本地账号。LDAP/AD 接入时在此追加提供者，
	// 登录 handler 只依赖 Registry，不再直接调用 ValidateLogin。
	authenticator := auth.NewRegistry(service.NewLocalProvider(userService))

	// 边端设备服务：管理路由与上传鉴权共用同一实例
	edgeService := service.NewEdgeService(client)

	// 操作审计：写操作与登录的留痕。挂载见 registerRoutes。
	auditService := service.NewAuditService(client)

	// 边端更新包（ADR-22）：文件落 OTA_DIR，任务状态由边端上报。
	otaDir := o.otaDir
	if otaDir == "" {
		otaDir = "ota"
	}
	otaService := service.NewOTAService(client, otaDir)
	otaService.SetPublisher(hub.Broadcast)

	s := &CenterServer{
		router:        router,
		client:        client,
		jwtAuth:       jwtAuth,
		uploadHandler: uploadHandler,
		dataProvider:  dataProvider,
		userService:   userService,
		authenticator: authenticator,
		edgeService:   edgeService,
		auditService:  auditService,
		otaService:    otaService,
		hub:           hub,
		tlsCertFile:   o.tlsCertFile,
		tlsKeyFile:    o.tlsKeyFile,
		server: &http.Server{
			Addr:    fmt.Sprintf(":%d", port),
			Handler: router,
		},
	}

	// 注册路由
	s.haWritable.Store(true)
	s.registerRoutes()
	s.registerHARoutes()

	// 托管管理后台前端：一个端口同时提供 API 与页面，现场不需要另装 Node。
	// 产物缺失时只告警，纯 API 部署不受影响。
	// 目录优先用注入值（配置外部化），未注入时回退 UI_DIR 环境变量。
	uiDir := o.uiDir
	if uiDir == "" {
		uiDir = uiDirFromEnv()
	}
	serveUI(router, uiDir)

	return s
}

// registerRoutes 注册路由
func (s *CenterServer) registerRoutes() {
	// API v1路由组
	v1 := s.router.Group("/v1")
	// 待机只读模式（ADR-19）：写请求一律 503。挂在组上而不是逐个路由，
	// 新增写接口时不会漏掉；GET 查询在看板上仍可用。
	v1.Use(s.haWriteGuard())

	// 公开路由（不需要认证）
	{
		v1.POST("/login", s.handleLogin)
	}

	// 实时推送（ADR-13）。
	//
	// 浏览器的 WebSocket 握手不能自定义 Authorization 头，token 只能走
	// 查询参数；tokenFromQuery 把它搬进标准头后，后续链路与普通管理接口
	// 完全一致（签名、设备凭证拒绝、停用账号刷新），不单独开一套鉴权。
	v1.GET("/ws",
		tokenFromQuery(),
		s.jwtMiddleware(),
		requireUserPrincipal(),
		s.requireActiveUser(),
		realtime.Handler(s.hub),
	)

	// 认证路由（需要JWT，且必须是用户身份）
	//
	// requireUserPrincipal 挂在组本身而非逐个管理子组上，目的是让「拒绝设备凭证」
	// 成为所有已认证非设备路由的**默认**行为。挂在子组上时，新增一个管理组只要
	// 忘记加这一行，持有 Edge token 的设备就能直接调用它 —— 例如
	// POST /v1/users 可以创建 role=admin 的账号（UserService.CreateUser 不校验
	// role），从而把设备凭证洗成真正的用户 JWT。默认拒绝才是安全的默认值。
	//
	// 设备路由（/v1/edges/:code/upload、/:code/base-data）在下面的 edge 组里，
	// 不经过本组，因此仍可被设备凭证访问。
	authorized := v1.Group("")
	authorized.Use(s.jwtMiddleware())
	// 审计必须挂在身份守卫**之前**：设备凭证越权、停用账号、角色不足三类
	// 拒绝都发生在后续中间件里，挂在它们之后就只剩成功记录。位置在
	// jwtMiddleware 之后，因此拒绝记录的 actor 仍来自已验签的 claims。
	authorized.Use(s.auditWrites())
	authorized.Use(requireUserPrincipal())
	// 用数据库刷新身份：token 内的角色与激活状态是签发时的快照，
	// 停用账号或降级角色必须立即生效，而不是等 token 过期（默认 2 小时）。
	// 设备凭证在上一步已被拒绝，且设备路由走独立的 edge 组，不受影响。
	authorized.Use(s.requireActiveUser())
	{
		// 批次管理
		lotService := service.NewLotService(s.client)
		lotHandler := centerv1.NewLotHandler(lotService)

		lots := authorized.Group("/lots")
		{
			lots.GET("", lotHandler.ListLots)
			lots.GET("/:id", lotHandler.GetLot)
			// 写接口不在 Center：批次由 Edge 创建并上传（数据归属单向）
		}

		// 丝锭管理
		bobbinService := service.NewBobbinService(s.client)
		bobbinHandler := centerv1.NewBobbinHandler(bobbinService)

		bobbins := authorized.Group("/bobbins")
		{
			bobbins.GET("", bobbinHandler.ListBobbins)
			bobbins.GET("/:id", bobbinHandler.GetBobbin)
			// 写接口不在 Center：丝饼的全部信息来自 Edge
		}

		// 质检记录（只读）
		//
		// 供批次详情页展示质检结果。不挂 requireRole：与批次、丝锭同属
		// 「全部已登录角色」可读的数据（spec §6.3）。
		gradeService := service.NewGradeService(s.client)
		gradeHandler := centerv1.NewGradeHandler(gradeService)
		authorized.GET("/grades", gradeHandler.ListGrades)

		// 等级字典管理（仅管理员）
		//
		// GET /v1/grades 是质检记录（业务数据），这里是 grades 表的字典本身：
		// 写入的条目会经 base-data 下发到每台边端，因此写入口只对 admin 开放。
		// 不提供 DELETE：bobbins.grade / doffings.grade 等是字符串引用，
		// 删除会断开历史数据；停用（is_active=false）即可阻止继续使用。
		gradeDictionaryService := service.NewGradeDictionaryService(s.client)
		gradeDictionaryHandler := centerv1.NewGradeDictionaryHandler(gradeDictionaryService)

		gradeDefinitions := authorized.Group("/grade-definitions", requireRole("admin"))
		{
			gradeDefinitions.GET("", gradeDictionaryHandler.ListGradeDefinitions)
			gradeDefinitions.POST("", gradeDictionaryHandler.CreateGradeDefinition)
			gradeDefinitions.PUT("/:id", gradeDictionaryHandler.UpdateGradeDefinition)
		}

		// 缺陷代码字典（仅管理员，EDGE-024）。
		//
		// 与等级字典同一套规则：写入口只在 Center、仅 admin；停用代替删除；
		// 条目经 base-data 下发到每台边端。
		defectCodeService := service.NewDefectCodeService(s.client)
		defectCodeHandler := centerv1.NewDefectCodeHandler(defectCodeService)

		defectCodes := authorized.Group("/defect-codes", requireRole("admin"))
		{
			defectCodes.GET("", defectCodeHandler.ListDefectCodes)
			defectCodes.POST("", defectCodeHandler.CreateDefectCode)
			defectCodes.PUT("/:id", defectCodeHandler.UpdateDefectCode)
		}

		// 落纱记录（只读）
		//
		// 与 Edge 侧的 /v1/doffing 分开：那边是落纱操作入口（创建/确认/取消），
		// 这里是 Center 的查询视图。
		doffingService := service.NewDoffingService(s.client)
		doffingHandler := centerv1.NewCenterDoffingHandler(doffingService)
		authorized.GET("/doffings", doffingHandler.ListDoffings)

		// 托盘（只读）
		//
		// 同一 PalletService，但这里只挂查询：写接口在 Edge 侧，
		// 托盘由包装线产生，Center 不得创建或修改。
		palletService := service.NewPalletService(s.client)
		palletHandler := centerv1.NewCenterPalletHandler(palletService)

		pallets := authorized.Group("/pallets")
		{
			pallets.GET("", palletHandler.ListPallets)
			pallets.GET("/:id", palletHandler.GetPallet)
		}

		// 落纱桶（只读）：写接口在 Edge 侧，桶由落纱工位产生。
		barrelService := service.NewBarrelService(s.client)
		barrelHandler := centerv1.NewCenterBarrelHandler(barrelService)

		barrels := authorized.Group("/barrels")
		{
			barrels.GET("", barrelHandler.ListBarrels)
			barrels.GET("/:id", barrelHandler.GetBarrel)
		}

		// 纸箱（只读）：DTY 专属环节，写接口在 Edge 侧。
		cartonService := service.NewCartonService(s.client)
		cartonHandler := centerv1.NewCenterCartonHandler(cartonService)

		cartons := authorized.Group("/cartons")
		{
			cartons.GET("", cartonHandler.ListCartons)
			cartons.GET("/:id", cartonHandler.GetCarton)
		}

		// 吊车（只读）
		moduleService := service.NewModuleService(s.client)
		moduleHandler := centerv1.NewCenterModuleHandler(moduleService)

		modules := authorized.Group("/modules")
		{
			modules.GET("", moduleHandler.ListModules)
			modules.GET("/:id", moduleHandler.GetModule)
		}

		// 报表（全部已登录角色）
		//
		// 不挂 requireRole：spec 2026-10-12 §6.3 的权限矩阵把报表与
		// GET /v1/lots、/v1/bobbins 同列为「全部已登录角色」可访问。
		// 组级 requireUserPrincipal 仍然生效（挡设备凭证）。
		reportService := service.NewReportService(s.client)
		reportHandler := centerv1.NewReportHandler(reportService)

		reports := authorized.Group("/reports")
		{
			reports.GET("/quality-distribution", reportHandler.QualityDistribution)
			reports.GET("/machine-operator", reportHandler.MachineOperator)
			reports.GET("/production-overview", reportHandler.ProductionOverview)
			// 质量趋势（SPC，CTR-012）。
			reports.GET("/spc", reportHandler.SPC)
			// POY → DTY 追溯（CTR-015）。
			reports.GET("/poy-to-dty", reportHandler.POYToDTY)
		}

		// 告警历史（CTR-062，全部已登录角色，只读）。
		//
		// 告警由边端产生并上传；Center 不提供触发/解除入口 ——
		// 解除是现场动作，在边端完成，避免两边状态各说各话。
		alarmService := service.NewAlarmService(s.client)
		alarmHandler := centerv1.NewCenterAlarmHandler(alarmService)
		authorized.GET("/alarms", alarmHandler.ListAlarms)

		// 用户管理（仅管理员）
		userService := service.NewUserService(s.client)
		userHandler := centerv1.NewUserHandler(userService)

		users := authorized.Group("/users", requireRole("admin"))
		{
			users.POST("", userHandler.CreateUser)
			users.GET("", userHandler.ListUsers)
			users.GET("/:id", userHandler.GetUser)
			users.PUT("/:id", userHandler.UpdateUser)
			users.DELETE("/:id", userHandler.DeleteUser)
			// 管理员重置他人密码：不校验旧密码，故必须留在 admin 组内。
			users.PUT("/:id/password/reset", userHandler.ResetPassword)
		}

		// PUT /v1/users/:id/password 的允许角色是「admin 或本人」（spec 权限矩阵），
		// 不是 admin-only：挂在 users 组内时，除 admin 外没有任何角色能改自己的密码
		// （ChangePassword 的签名不含调用者身份，「仅本人」只能在 handler 层判定）。
		// 注意这是**移动**而非新增 —— 同路径注册两次会让 gin 装配路由时 panic。
		authorized.PUT("/users/:id/password", userHandler.ChangePassword)

		// GET /v1/users/me 必须对所有已登录角色开放：它返回调用者自己的信息，
		// 是前端判断角色、渲染菜单的依据。挂在 admin 组内会让 viewer 登录后
		// 拿不到自己的角色。注意 /me 在此处**移出**了 users 组，不是新增 ——
		// 同路径注册两次会让 gin 在装配路由时 panic。
		authorized.GET("/users/me", userHandler.GetCurrentUser)

		// 边端设备管理（仅管理员）
		edgeAdminHandler := centerv1.NewEdgeHandler(s.edgeService, s.jwtAuth)

		// 组级已带 requireUserPrincipal，此处不再重复挂载。
		edgesAdmin := authorized.Group("/edges", requireRole("admin"))
		{
			edgesAdmin.POST("", edgeAdminHandler.CreateEdge)
			edgesAdmin.GET("", edgeAdminHandler.ListEdges)
			edgesAdmin.GET("/:code", edgeAdminHandler.GetEdge)
			edgesAdmin.POST("/:code/token", edgeAdminHandler.IssueToken)
		}

		// 操作审计（仅管理员，只读）
		//
		// 不提供 POST/PUT/DELETE：审计只追加，任何修改接口都会让「日志可信」
		// 这一前提失效。保留期清理走后台任务，不暴露为 HTTP 入口。
		// 查询本身不产生审计记录（auditWrites 只处理写方法）。
		auditLogHandler := centerv1.NewAuditLogHandler(s.auditService)
		auditLogs := authorized.Group("/audit-logs", requireRole("admin"))
		{
			auditLogs.GET("", auditLogHandler.ListAuditLogs)
		}

		// 边端更新包（仅管理员，ADR-22 / CTR-080 ~ CTR-083）。
		//
		// 上传与下发都是影响全场的动作：版本包写错目录会导致边端升级失败，
		// 下发目标选错会让未测试的版本进车间。因此只对 admin 开放。
		otaHandler := centerv1.NewOTAHandler(s.otaService)
		ota := authorized.Group("/ota", requireRole("admin"))
		{
			ota.POST("/releases", otaHandler.UploadRelease)
			ota.GET("/releases", otaHandler.ListReleases)
			ota.POST("/releases/:id/tasks", otaHandler.CreateTasks)
			ota.GET("/tasks", otaHandler.ListTasks)
			ota.GET("/tasks/:id/events", otaHandler.ListTaskEvents)
		}
	}

	// 边端数据同步路由（需要Edge Token）
	edge := v1.Group("/edges")
	edge.Use(s.jwtMiddleware())
	{
		edge.POST("/:code/upload", s.handleEdgeUpload)
		edge.GET("/:code/base-data", s.handleBaseDataPull)

		// 边端更新（ADR-22 / CTR-085 ~ CTR-087）。
		// 与上传共用设备鉴权：版本包是程序本体，不能让任意能访问端口的
		// 机器拉取；任务状态也只能由目标边端自己上报。
		edge.GET("/:code/ota/check", s.handleOTACheck)
		edge.GET("/:code/ota/download/:version", s.handleOTADownload)
		edge.POST("/:code/ota/tasks/:task/status", s.handleOTAStatus)
	}
}

// tokenFromQuery 把 ?token= 搬到 Authorization 头。
//
// 只为 WebSocket 握手准备：浏览器 WebSocket API 无法设置自定义头，
// 而 jwtMiddleware 只认标准头。查询参数里的 token 会出现在访问日志中，
// 内网看板场景可以接受；对外暴露时应放在反向代理的日志脱敏之后。
func tokenFromQuery() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("Authorization") == "" {
			if token := c.Query("token"); token != "" {
				c.Request.Header.Set("Authorization", "Bearer "+token)
			}
		}
		c.Next()
	}
}

// jwtMiddleware JWT认证中间件
func (s *CenterServer) jwtMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "未提供认证token"))
			c.Abort()
			return
		}

		claims, err := s.jwtAuth.ParseToken(authHeader)
		if err != nil {
			c.JSON(http.StatusUnauthorized, api.Error(api.CodeTokenInvalid, "token无效"))
			c.Abort()
			return
		}

		// 将claims存入gin.Context（使用gin的Set方法）
		c.Set(string(middleware.ClaimsKey), claims)

		c.Next()
	}
}

// requireUserPrincipal 拒绝携带设备凭证（DeviceID 非空）的请求。
//
// Center 的用户 token 与 Edge token 用同一个 SecretKey 签名
// （api/middleware/jwt.go 中 GenerateToken 与 GenerateEdgeToken 均调用
// SignedString(j.config.SecretKey)），因此 jwtMiddleware 只能证明"签名有效"，
// 无法区分身份类型。若不在管理路由上加这道校验，持有自身 Edge token 的设备
// 就能调用 POST /v1/edges/:code/token，为任意其它已注册设备签发凭证。
func requireUserPrincipal() gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, exists := c.Get(string(middleware.ClaimsKey))
		if !exists {
			c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "未提供认证token"))
			c.Abort()
			return
		}

		claims, ok := raw.(*middleware.JWTClaims)
		if !ok || claims.DeviceID != "" {
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "设备凭证无权访问管理接口"))
			c.Abort()
			return
		}

		c.Next()
	}
}

// handleLogin 登录处理
//
// 登录是唯一不经过 auditWrites 的写操作：它在公开组、没有 claims。
// 因此成功与失败都在这里显式留痕，失败记录清洗后的用户名与原因码；
// 密码只参与校验，**从不**传给 recordLoginAudit。
func (s *CenterServer) handleLogin(c *gin.Context) {
	var req struct {
		Username string `json:"username" binding:"required"`
		Password string `json:"password" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		// req.Username 可能已部分填充；recordLoginAudit 会清洗并截断。
		s.recordLoginAudit(c, req.Username, "", "", "malformed", http.StatusBadRequest)
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	// 走认证链（NFR-016）：当前只有本地账号，行为与直接调用 ValidateLogin 一致。
	// 后续注册 LDAP/AD 提供者时，本 handler 无需改动。
	identity, err := s.authenticator.Authenticate(c.Request.Context(), req.Username, req.Password)
	if err != nil {
		// 原因码只区分可行动的三类：凭证错误、账号停用、其余（目录/库/内部）故障。
		// 用户名不存在与密码错误合并为 bad_credentials —— 分开记录等于把
		// 「哪些用户名存在」写进审计表，反而扩大了账号枚举面。
		reason := "db_error"
		switch {
		case errors.Is(err, auth.ErrInvalidCredentials):
			reason = "bad_credentials"
		case errors.Is(err, auth.ErrAccountDisabled):
			reason = "inactive"
		}
		s.recordLoginAudit(c, req.Username, "", "", reason, http.StatusUnauthorized)

		c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "用户名或密码错误"))
		return
	}

	// 生成JWT token
	token, err := s.jwtAuth.GenerateToken(identity.UserID, identity.Username, []string{identity.Role})
	if err != nil {
		s.recordLoginAudit(c, identity.Username, "", "", "internal", http.StatusInternalServerError)
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeInternalError, "生成token失败"))
		return
	}

	s.recordLoginAudit(c, identity.Username, identity.UserID, identity.Role, "", http.StatusOK)

	c.JSON(http.StatusOK, api.Success(gin.H{
		"token": token,
		"user": gin.H{
			"id":        identity.UserID,
			"username":  identity.Username,
			"full_name": identity.DisplayName,
			"role":      identity.Role,
		},
	}))
}

// normalizeIP 把 IP 字符串规范化为可比较的形式。
//
// 必须规范化再比较：ClientIP() 返回的是 X-Forwarded-For 头里的原始字符串
// （而非 net.IP.String()），因此可能带前导零、IPv6 方括号或 IPv4 映射前缀
// （::ffff:203.0.113.9）。直接与注册值做字符串相等判断会把同一台正确的主机
// 误判为不匹配，产生难以排查的 403。
//
// 解析失败时返回空串，调用方据此拒绝请求 —— 规范化失败必须 fail closed。
func normalizeIP(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	// 去掉可能的端口，以及 IPv6 的方括号
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = host
	}
	trimmed = strings.TrimPrefix(strings.TrimSuffix(trimmed, "]"), "[")

	ip := net.ParseIP(trimmed)
	if ip == nil {
		return ""
	}

	// 统一映射形式，使 ::ffff:203.0.113.9 与 203.0.113.9 可比
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.String()
}

// authenticateEdge 对上传请求做四重校验，返回权威的设备记录。
//
// 校验顺序与理由：
//  1. token 有效且带 DeviceID —— HMAC 签名，不可伪造
//  2. DeviceID 对应的设备已注册 —— 未注册设备不得被自动接纳
//  3. URL 的 :code 与 token 的 DeviceID 一致 —— 防 A 持己方 token 冒充 B
//  4. ClientIP 与注册的 ip_address 一致 —— 第二重约束
//
// 校验通过后，调用方必须使用返回记录中的 ID 作为数据归属，
// 不得采信请求体里的 edge_id。
//
// 校验失败时已写入响应，返回的 error 仅供调用方提前 return 使用。
func authenticateEdge(c *gin.Context, svc *service.EdgeService) (*service.EdgeResponse, error) {
	// 注意：Center 的 jwtMiddleware 用 c.Set 写入 gin 自己的 Keys map，
	// 而 middleware.GetClaimsFromContext 读的是 c.Request.Context()。
	// 二者不互通（gin 的 Value() 只对 string 类型的 key 回退查 Keys，
	// 而 ClaimsKey 是自定义类型），因此这里必须用 c.Get 读取 —— 与
	// api/center/v1/user.go:130 的既有写法保持一致。
	rawClaims, exists := c.Get(string(middleware.ClaimsKey))
	if !exists {
		c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "缺少设备凭证"))
		return nil, errors.New("missing device claims")
	}

	claims, ok := rawClaims.(*middleware.JWTClaims)
	if !ok || claims.DeviceID == "" {
		c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "设备凭证无效"))
		return nil, errors.New("invalid device claims")
	}

	edgeRow, err := svc.GetEdgeByCode(c.Request.Context(), claims.DeviceID)
	if err != nil {
		if errors.Is(err, service.ErrEdgeNotRegistered) {
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "设备未注册"))
			return nil, err
		}
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return nil, err
	}

	if c.Param("code") != claims.DeviceID {
		c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "凭证与请求设备不符"))
		return nil, errors.New("edge code mismatch")
	}

	clientIP := normalizeIP(c.ClientIP())
	registeredIP := normalizeIP(edgeRow.IPAddress)
	if clientIP == "" || registeredIP == "" || clientIP != registeredIP {
		c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "来源IP与注册地址不符"))
		return nil, errors.New("ip mismatch")
	}

	return edgeRow, nil
}

// handleEdgeUpload 处理边端数据上传
func (s *CenterServer) handleEdgeUpload(c *gin.Context) {
	var req struct {
		EdgeID  string `json:"edge_id"`
		Cursor  int64  `json:"cursor"`
		Entries []struct {
			Table     string                 `json:"table"`
			Operation string                 `json:"operation"`
			ID        string                 `json:"id"`
			Data      map[string]interface{} `json:"data"`
		} `json:"entries"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	edgeRow, err := authenticateEdge(c, s.edgeService)
	if err != nil {
		return // authenticateEdge 已写响应
	}

	// 权威身份由 Center 推导，忽略请求体中的 edge_id。
	//
	// 这里必须传设备 UUID，不能传 EdgeCode：lot.edge_id 是
	// field.UUID("edge_id", uuid.UUID{})，指向 edges.id 的外键。
	// 传 "edge-001" 这类编码时 uuid.Parse 会返回
	// "invalid UUID length: 8"，调用方退化为 uuid.Nil，
	// SetEdgeID 的条件分支永不触发，外键恒为 NULL ——
	// 与「身份被伪造」在观测上无法区分，等于白做这层鉴权。
	uploadReq := &models.UploadRequest{
		EdgeID: edgeRow.ID, // UUID 字符串，非 EdgeCode
		Cursor: req.Cursor,
	}
	for _, e := range req.Entries {
		entryID, idErr := uuid.Parse(e.ID)
		if idErr != nil {
			c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError,
				fmt.Sprintf("entry id 非法: %q", e.ID)))
			return
		}
		uploadReq.Entries = append(uploadReq.Entries, models.UploadEntry{
			Table:     e.Table,
			Operation: e.Operation,
			ID:        entryID,
			Data:      e.Data,
		})
	}

	resp, err := s.uploadHandler.HandleUpload(c.Request.Context(), uploadReq)
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}

	// 心跳：鉴权成功即视为设备在线
	if hbErr := s.edgeService.UpdateHeartbeat(c.Request.Context(), edgeRow.EdgeCode); hbErr != nil {
		log.Printf("⚠️  刷新设备心跳失败 %s: %v", edgeRow.EdgeCode, hbErr)
	}

	c.JSON(http.StatusOK, api.Success(resp))
}

// handleBaseDataPull 处理基础数据拉取
//
// 与上传端点共用同一套设备鉴权：未接线前该端点直接返回空 map 却报 200，
// 既是假成功，也对未注册设备开放。
func (s *CenterServer) handleBaseDataPull(c *gin.Context) {
	edgeRow, err := authenticateEdge(c, s.edgeService)
	if err != nil {
		return // authenticateEdge 已写响应
	}

	// 权威身份取自鉴权结果，不读请求里的 edge_id。
	tables := c.QueryArray("tables")

	resp, err := s.dataProvider.HandlePullRequest(c.Request.Context(), &models.BaseDataPullRequest{
		EdgeID: edgeRow.EdgeCode,
		Tables: tables,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}

	c.JSON(http.StatusOK, api.Success(resp))
}

// Start 启动服务器
func (s *CenterServer) Start() error {
	if s.tlsCertFile != "" && s.tlsKeyFile != "" {
		log.Printf("🔐 Center server starting on %s (HTTPS)", s.server.Addr)
		return s.server.ListenAndServeTLS(s.tlsCertFile, s.tlsKeyFile)
	}
	log.Printf("🚀 Center server starting on %s", s.server.Addr)
	return s.server.ListenAndServe()
}

// Shutdown 优雅关闭服务器
func (s *CenterServer) Shutdown(ctx context.Context) error {
	log.Println("⏹️  Shutting down center server...")
	return s.server.Shutdown(ctx)
}
