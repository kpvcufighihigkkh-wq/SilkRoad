package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/api"
	edgev1 "github.com/yourusername/igh-silkroad/api/edge/v1"
	"github.com/yourusername/igh-silkroad/api/middleware"
	"github.com/yourusername/igh-silkroad/internal/config"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
	"github.com/yourusername/igh-silkroad/internal/edge/ota"
	"github.com/yourusername/igh-silkroad/internal/edge/plc"
	"github.com/yourusername/igh-silkroad/internal/edge/printer"
	"github.com/yourusername/igh-silkroad/internal/edge/sorting"
	"github.com/yourusername/igh-silkroad/internal/service"
	"github.com/yourusername/igh-silkroad/internal/sync/edge"
	"github.com/yourusername/igh-silkroad/internal/telemetry"
)

// EdgeServer 边端HTTP服务器
type EdgeServer struct {
	router      *gin.Engine
	server      *http.Server
	client      *ent.Client
	edgeID      string
	centerURL   string
	jwtAuth     *middleware.JWTAuth
	userService *service.UserService
	syncClient  *edge.SyncClient
	uploader    *edge.Uploader

	// loginAllowedPrefixes 是登录来源白名单（EDGE-065）。空切片表示不限制。
	// 运行期可热更新（NFR-073），由 loginMu 保护。
	loginMu              sync.RWMutex
	loginAllowedPrefixes []netip.Prefix

	// printerMgr 是标签打印机管理器（EDGE-040~043）。
	// nil 表示本边端未配置打印，相关接口统一返回 503。
	printerMgr *printer.Manager

	// sortingSvc 是自动分拣决策（EDGE-022）。
	// nil 表示本边端未配置分拣分区，相关接口统一返回 503。
	sortingSvc *sorting.Service

	// otaChecker 是更新检查器（ADR-22）。nil 表示未接入（测试或纯 API 部署）。
	otaChecker *ota.Checker

	// draining 为 true 时拒绝新的写请求，等待在途请求收尾（EDGE-085）。
	draining atomic.Bool
	inFlight atomic.Int64

	// TLS 证书路径（NFR-015）；两者都非空时以 HTTPS 提供服务。
	tlsCertFile string
	tlsKeyFile  string

	// deprecation 是废弃 API 标记索引（NFR-052）。
	// 构造时为空表，main 通过 SetDeprecatedRoutes 注入配置。
	deprecation *deprecationRegistry
}

// NewEdgeServer 创建边端服务器
//
// centerToken 为访问 Center 上传端点的设备凭证（CENTER_TOKEN），
// 由调用方从环境读取后传入 —— 本包不直接依赖环境变量。
//
// loginAllowedPrefixes 是启动时由 config.LoginAllowedPrefixes 解析好的
// 登录 IP 白名单；不传表示不限制（开发默认）。用可变参数而不是新构造函数，
// 是为了让现有调用点（含测试）无需改动，同时把「白名单是启动期配置」
// 固定在构造阶段，而不是运行期可随意改的字段。
func NewEdgeServer(client *ent.Client, edgeID, centerURL, jwtSecret, centerToken string, port int, loginAllowedPrefixes ...netip.Prefix) *EdgeServer {
	// 设置Gin模式
	gin.SetMode(gin.ReleaseMode)

	router := gin.New()
	router.Use(gin.Logger())
	router.Use(gin.Recovery())
	// OpenTelemetry（NFR-036）：未配置 OTLP 端点时为 no-op，不产生上报。
	router.Use(telemetry.GinMiddleware("igh-edge"))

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

	// 废弃 API 标记（NFR-052）：清单由 main 在启动前注入，空清单零开销。
	// 必须在注册路由之前挂载 —— Gin 的处理器链在注册时固定。
	deprecation := newDeprecationRegistry(nil)
	router.Use(deprecation.middleware())

	// 健康检查
	router.GET("/health", func(c *gin.Context) {
		c.JSON(200, api.Success(gin.H{
			"status":  "ok",
			"edge_id": edgeID,
			"time":    time.Now().Format(time.RFC3339),
		}))
	})

	// JWT认证器
	jwtAuth := middleware.NewJWTAuth(&middleware.JWTConfig{
		SecretKey:       jwtSecret,
		ExpireDuration:  2 * time.Hour,
		RefreshDuration: 24 * time.Hour,
	})

	// 同步客户端：下行拉取 Center 的权威配置（线体、等级字典）
	syncClient := edge.NewSyncClient(client, edgeID, centerURL, centerToken)

	// 上传器：唯一的上传路径
	uploader := edge.NewUploader(client, edgeID, centerURL, centerToken)

	s := &EdgeServer{
		router:               router,
		client:               client,
		edgeID:               edgeID,
		centerURL:            centerURL,
		jwtAuth:              jwtAuth,
		userService:          service.NewUserService(client),
		syncClient:           syncClient,
		uploader:             uploader,
		loginAllowedPrefixes: loginAllowedPrefixes,
		deprecation:          deprecation,
		server: &http.Server{
			Addr:    fmt.Sprintf(":%d", port),
			Handler: router,
		},
	}

	// 注册路由
	s.registerRoutes()

	return s
}

// Uploader 返回本服务器的上传器。
//
// 调度器必须复用同一个实例：上传器无并发保护，两个实例并发扫描并标记
// 待同步记录会产生竞态，也不便于观测。
func (s *EdgeServer) Uploader() *edge.Uploader {
	return s.uploader
}

// AttachPLC 挂上 PLC 采集状态接口。
//
// 必须在 Start 之前调用（路由注册发生在启动前）。采集自身由调用方
// 用 ctx 管理生命周期；这里只读状态，不负责启停。
func (s *EdgeServer) AttachPLC(mgr *plc.Manager, queue *plc.Queue) {
	s.router.GET("/v1/edge/plc/status", func(c *gin.Context) {
		data := gin.H{"devices": []plc.DeviceStatus{}}
		if mgr != nil {
			data["devices"] = mgr.Status()
		}
		if queue != nil {
			data["queue"] = gin.H{
				"len":     queue.Len(),
				"cap":     queue.Cap(),
				"dropped": queue.Dropped(),
			}
		}
		c.JSON(http.StatusOK, api.Success(data))
	})
	s.router.GET("/v1/edge/plc/values", func(c *gin.Context) {
		code := c.Query("device")
		if mgr == nil || code == "" {
			c.JSON(http.StatusBadRequest, api.Error(400, "device 参数必填"))
			return
		}
		values := mgr.Values(code)
		if values == nil {
			c.JSON(http.StatusNotFound, api.Error(404, "设备未配置"))
			return
		}
		c.JSON(http.StatusOK, api.Success(gin.H{"device": code, "values": values}))
	})
}

// AttachSorting 挂上自动分拣决策服务（EDGE-022）。
//
// 必须在 Start 之前调用；只提供决策查询，执行机构协议未提供。
func (s *EdgeServer) AttachSorting(svc *sorting.Service) {
	s.sortingSvc = svc
}

// AttachOTA 挂上更新检查器（ADR-22 / EDGE-094），供手动触发接口使用。
func (s *EdgeServer) AttachOTA(checker *ota.Checker) {
	s.otaChecker = checker
}

// SetTLS 启用 HTTPS（NFR-015）。必须在 Start 之前调用。
// 参数成对性已由 config.Validate 保证。
func (s *EdgeServer) SetTLS(certFile, keyFile string) {
	s.tlsCertFile = certFile
	s.tlsKeyFile = keyFile
}

// SetDeprecatedRoutes 注入废弃 API 清单（NFR-052）。必须在 Start 之前调用。
func (s *EdgeServer) SetDeprecatedRoutes(routes []config.DeprecatedRoute) {
	s.deprecation.set(routes)
}

// drainGuard 在更新排空期间拒绝新的写请求（EDGE-085）。
//
// 只拦写方法：GET /health 等只读接口继续可用，便于更新脚本与看板
// 观察状态。计数在途请求供 Drain 等待收尾。
func (s *EdgeServer) drainGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		if s.draining.Load() {
			c.Header("Retry-After", "5")
			c.JSON(http.StatusServiceUnavailable,
				api.Error(503, "边端正在安装更新，请稍后重试"))
			c.Abort()
			return
		}
		s.inFlight.Add(1)
		defer s.inFlight.Add(-1)
		c.Next()
	}
}

// Drain 进入排空状态并等待在途写请求结束（EDGE-085）。
//
// 等待有上限：个别请求（例如打印机阻塞）不能无限拖住更新，
// 超时后照常执行安装；未完成的请求由进程重启自然终止。
func (s *EdgeServer) Drain(ctx context.Context) {
	s.draining.Store(true)
	log.Println("🛑 边端进入更新排空状态，暂停接受新的写请求")

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if s.inFlight.Load() == 0 {
			log.Println("✅ 在途请求已收尾，可以安装")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			log.Printf("⚠️  排空等待超时，仍有 %d 个在途请求", s.inFlight.Load())
			return
		case <-ticker.C:
		}
	}
}

// Resume 退出排空状态，恢复接受写请求（安装失败时调用）。
func (s *EdgeServer) Resume() {
	if s.draining.Swap(false) {
		log.Println("🟢 更新未完成，边端恢复接受写请求")
	}
}

// handleOTAUpdateCheck 手动触发一次更新检查（EDGE-094）。
//
// 异步执行并立即返回：检查可能包含数十 MB 下载与安装，同步等待会让
// 调用方超时。Checker 内部串行化，重复触发不会并发下载。
func (s *EdgeServer) handleOTAUpdateCheck(c *gin.Context) {
	if s.otaChecker == nil {
		c.JSON(http.StatusServiceUnavailable, api.Error(503, "本边端未启用更新检查"))
		return
	}
	go func() {
		if _, err := s.otaChecker.Check(context.Background()); err != nil {
			log.Printf("⚠️  手动触发更新检查失败: %v", err)
		}
	}()
	c.JSON(http.StatusOK, api.Success(gin.H{"triggered": true}))
}

// AttachPrinter 挂上标签打印机管理器（EDGE-040~043）。
//
// 必须在 Start 之前调用；打印机的队列与消费者由管理器自己管理，
// 这里只提供查询与触发接口。
func (s *EdgeServer) AttachPrinter(mgr *printer.Manager) {
	s.printerMgr = mgr
}

// requirePrinter 在未配置打印机时统一回 503。
func (s *EdgeServer) requirePrinter(c *gin.Context) bool {
	if s.printerMgr == nil {
		c.JSON(http.StatusServiceUnavailable, api.Error(503, "本边端未配置打印机（EDGE_PRINTER_FILE 为空）"))
		return false
	}
	return true
}

func (s *EdgeServer) listPrinters(c *gin.Context) {
	if !s.requirePrinter(c) {
		return
	}
	c.JSON(http.StatusOK, api.Success(gin.H{"printers": s.printerMgr.Status()}))
}

func (s *EdgeServer) listPrinterTemplates(c *gin.Context) {
	if !s.requirePrinter(c) {
		return
	}
	c.JSON(http.StatusOK, api.Success(gin.H{"templates": s.printerMgr.TemplateNames()}))
}

type printLabelReq struct {
	// Template 留空时用打印机的默认模板。
	Template string         `json:"template"`
	Data     map[string]any `json:"data"`
}

func (s *EdgeServer) printLabel(c *gin.Context) {
	if !s.requirePrinter(c) {
		return
	}
	var req printLabelReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(400, "请求体解析失败: "+err.Error()))
		return
	}
	if err := s.printerMgr.Print(c.Param("code"), req.Template, req.Data); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(400, err.Error()))
		return
	}
	// 入队即返回：真实送达结果看 GET /v1/edge/printers 的 printed/failed。
	c.JSON(http.StatusOK, api.Success(gin.H{"queued": true}))
}

func (s *EdgeServer) checkPrinter(c *gin.Context) {
	if !s.requirePrinter(c) {
		return
	}
	st, err := s.printerMgr.Check(c.Param("code"))
	if st.Code == "" {
		c.JSON(http.StatusNotFound, api.Error(404, err.Error()))
		return
	}
	// 探测失败不是服务错误：打印机断电/换纸本来就该让调用方看到离线状态。
	c.JSON(http.StatusOK, api.Success(st))
}

// registerRoutes 注册路由
func (s *EdgeServer) registerRoutes() {
	// API v1路由组
	v1 := s.router.Group("/v1")
	// 更新排空（EDGE-085）：draining 时拒绝新的写请求并统计在途请求。
	v1.Use(s.drainGuard())

	// 公开路由（不需要认证）
	{
		v1.POST("/login", s.handleLogin)
	}

	// 认证路由（需要JWT）
	//
	// 三层依次收窄：
	//   jwtMiddleware        —— 证明 token 由本边端签发且未过期；
	//   requireEdgeActiveUser —— 用库里的权威状态刷新身份（停用/删除/降级立即生效）；
	//   requireEdgeOperator   —— 写操作要求 operator 及以上，读操作对 viewer 放行。
	authorized := v1.Group("")
	authorized.Use(s.jwtMiddleware())
	authorized.Use(s.requireEdgeActiveUser())
	authorized.Use(s.requireEdgeOperator())
	{
		// 批次：Edge 是批次的产生方，Center 只读。
		//
		// 开工时刻 start_time 在此写定 —— 看板一（生产概览）依赖它做区间过滤，
		// 此前全仓库没有任何代码写这一列。
		lotService := service.NewLotService(s.client)
		lotHandler := edgev1.NewLotHandler(lotService)

		lots := authorized.Group("/lots")
		{
			lots.POST("", lotHandler.CreateLot)              // 创建批次并记录开工时刻
			lots.PUT("/:id/status", lotHandler.UpdateStatus) // 状态流转（写结束时刻）
			lots.PATCH("/:id/lock", lotHandler.SetLock)      // 打包锁定/解锁（EDGE-034）
		}

		// 落纱操作
		doffingService := service.NewDoffingService(s.client)
		doffingHandler := edgev1.NewDoffingHandler(doffingService)

		doffing := authorized.Group("/doffing")
		{
			doffing.POST("", doffingHandler.CreateDoffing)             // 创建落纱操作
			doffing.GET("", doffingHandler.ListDoffing)                // 查询落纱记录
			doffing.GET("/:id", doffingHandler.GetDoffing)             // 获取落纱详情
			doffing.PUT("/:id/confirm", doffingHandler.ConfirmDoffing) // 确认落纱
			doffing.PUT("/:id/cancel", doffingHandler.CancelDoffing)   // 取消落纱
		}

		// 丝锭管理
		bobbinService := service.NewBobbinService(s.client)
		bobbinHandler := edgev1.NewBobbinHandler(bobbinService)

		bobbins := authorized.Group("/bobbins")
		{
			bobbins.GET("", bobbinHandler.ListBobbins)                   // 查询丝锭
			bobbins.GET("/:id", bobbinHandler.GetBobbin)                 // 获取丝锭详情
			bobbins.PUT("/:id/weigh", bobbinHandler.WeighBobbin)         // 称重
			bobbins.PUT("/:id/inspect", bobbinHandler.InspectBobbin)     // 质检
			bobbins.PUT("/:id/status", bobbinHandler.UpdateBobbinStatus) // 更新状态
			bobbins.POST("/:id/print", bobbinHandler.MarkBobbinPrinted)  // 标记已打印
		}

		// 自动分拣决策（EDGE-022）。
		//
		// 只给决策：等级 → 分区由 EDGE_SORTING_FILE 配置，执行机构协议未提供。
		sortingHandler := edgev1.NewSortingHandler(s.sortingSvc, bobbinService)
		sortingGroup := authorized.Group("/sorting")
		{
			sortingGroup.GET("/zones", sortingHandler.ListZones)
		}
		bobbins.GET("/:id/sorting-decision", sortingHandler.BobbinDecision)

		// 标签打印（EDGE-040 ~ EDGE-043）
		//
		// 必须挂在认证路由下：打印会真的出纸，不能任何能访问 8081 的
		// 机器都能触发。未配置打印机时接口返回 503，而不是假装成功。
		printers := authorized.Group("/printers")
		{
			printers.GET("", s.listPrinters)                   // 打印机状态
			printers.GET("/templates", s.listPrinterTemplates) // 已加载模板
			printers.POST("/:code/print", s.printLabel)        // 渲染并入队
			printers.POST("/:code/check", s.checkPrinter)      // 主动探测
		}

		// 托盘点：包装线创建托盘、码入丝锭、称重封托
		//
		// 只在 Edge 侧提供写接口 —— 托盘由包装线产生，Center 只读。
		palletService := service.NewPalletService(s.client)
		palletHandler := edgev1.NewPalletHandler(palletService)

		pallets := authorized.Group("/pallets")
		{
			pallets.POST("", palletHandler.CreatePallet)                 // 创建托盘
			pallets.POST("/:id/pack", palletHandler.PackBobbins)         // 丝锭码盘（POY/FDY）
			pallets.POST("/:id/pack-cartons", palletHandler.PackCartons) // 纸箱码垛（DTY）
			pallets.POST("/:id/seal", palletHandler.SealPallet)          // 封托
		}

		// 落纱桶：落纱工位建桶、按锭位装锭、封桶
		//
		// 写接口同样只在 Edge 侧，Center 只读。
		barrelService := service.NewBarrelService(s.client)
		barrelHandler := edgev1.NewBarrelHandler(barrelService)

		barrels := authorized.Group("/barrels")
		{
			barrels.POST("", barrelHandler.CreateBarrel)         // 创建桶
			barrels.POST("/:id/load", barrelHandler.LoadBobbins) // 按锭位装锭
			barrels.POST("/:id/seal", barrelHandler.SealBarrel)  // 封桶
		}

		// 纸箱：DTY 专属（装箱 → 封箱 → 8 箱/托盘码垛）
		//
		// 写接口只在 Edge 侧；POY/FDY 不走纸箱，由服务层按批次产品类型拒绝。
		cartonService := service.NewCartonService(s.client)
		cartonHandler := edgev1.NewCartonHandler(cartonService)

		cartons := authorized.Group("/cartons")
		{
			cartons.POST("", cartonHandler.CreateCarton)         // 创建纸箱
			cartons.POST("/:id/pack", cartonHandler.PackBobbins) // 丝锭装箱
			cartons.POST("/:id/seal", cartonHandler.SealCarton)  // 封箱
		}

		// 吊车：装两个落纱桶并在工段间流转
		//
		// 吊车是物流载具，写接口只在 Edge 侧。
		moduleService := service.NewModuleService(s.client)
		moduleHandler := edgev1.NewModuleHandler(moduleService)

		modules := authorized.Group("/modules")
		{
			modules.POST("", moduleHandler.CreateModule)            // 创建吊车
			modules.POST("/:id/load", moduleHandler.LoadBarrels)    // 装桶
			modules.POST("/:id/status", moduleHandler.UpdateStatus) // 更新状态
		}

		// 报表：边端落纱计数统计（EDGE-015）。
		//
		// 只统计本机产生的落纱，不做跨边端汇总；只读接口，operator 及以上可查。
		reportService := service.NewReportService(s.client)
		reportHandler := edgev1.NewReportHandler(reportService)

		reports := authorized.Group("/reports")
		{
			reports.GET("/doffing-stats", reportHandler.DoffingStats)
		}

		// 阈值告警（ADR-16 / CTR-060~062）。
		//
		// 告警由 PLC 规则动作产生；这里提供查询与人工解除。
		// Webhook 出口（CTR-063）由 ALARM_WEBHOOK 配置启用。
		alarmService := service.NewAlarmService(s.client)
		alarmHandler := edgev1.NewAlarmHandler(alarmService)

		alarms := authorized.Group("/alarms")
		{
			alarms.GET("", alarmHandler.ListAlarms)
			alarms.POST("/:id/resolve", alarmHandler.ResolveAlarm)
		}

		// 缺陷代码字典（只读，EDGE-024）。
		//
		// 字典由 Center 维护、经 base-data 下发；边端只读，供质检界面取值。
		defectCodeService := service.NewDefectCodeService(s.client)
		defectCodeHandler := edgev1.NewEdgeDefectCodeHandler(defectCodeService)
		authorized.GET("/defect-codes", defectCodeHandler.ListDefectCodes)

		// 数据同步
		sync := authorized.Group("/sync")
		{
			sync.POST("/upload", s.handleSyncUpload)        // 上传数据到中心
			sync.POST("/download", s.handleSyncDownload)    // 从中心下载数据
			sync.POST("/resync", s.handleSyncResync)        // 重置同步状态（failed 重传 / 全量重传）
			sync.POST("/ota-check", s.handleOTAUpdateCheck) // 手动触发一次更新检查（EDGE-094）
		}
	}
}

// jwtMiddleware JWT认证中间件
func (s *EdgeServer) jwtMiddleware() gin.HandlerFunc {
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

		// 将claims存入gin.Context
		c.Set(string(middleware.ClaimsKey), claims)

		c.Next()
	}
}

// currentClaims 从 gin 上下文取出 JWT claims。
func currentClaims(c *gin.Context) (*middleware.JWTClaims, bool) {
	raw, exists := c.Get(string(middleware.ClaimsKey))
	if !exists {
		return nil, false
	}
	claims, ok := raw.(*middleware.JWTClaims)
	if !ok || claims == nil {
		return nil, false
	}
	return claims, true
}

// requireEdgeActiveUser 用本地用户表的权威状态刷新调用者身份。
//
// 为什么不能只信 token：claims 里的角色是签发那一刻的快照，2 小时有效期内
// 不会变。停用一个工位账号、或把 operator 降级为 viewer 之后，旧 token 若
// 仍被放行，「停用」就只是一行数据库记录。边端请求量低，一次主键查询的
// 代价可以接受，换来的是停用/降级在下一请求立即生效。
//
// 失败语义与中心 requireActiveUser 对齐：查不到 → 401（身份无法证实）；
// 被停用 → 403 + 20004（身份已证实但无权）；数据库错误 → 500 且不放行。
// 设备凭证（DeviceID 非空）直接拒绝：它由中心签发、本就不该出现在工位业务里。
func (s *EdgeServer) requireEdgeActiveUser() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := currentClaims(c)
		if !ok {
			c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "未登录"))
			c.Abort()
			return
		}

		if claims.DeviceID != "" {
			log.Printf("event=authz_denied edge_id=%s user_id=%s role=%v method=%s path=%s ip=%s",
				s.edgeID, claims.UserID, claims.Roles,
				c.Request.Method, c.Request.URL.Path, c.ClientIP())
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "设备凭证无权访问该接口"))
			c.Abort()
			return
		}

		userID, err := uuid.Parse(claims.UserID)
		if err != nil {
			// 旧版硬编码 token 的 user_id="edge-user-id" 会命中这里，属预期迁移。
			c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "token 中的用户标识无效"))
			c.Abort()
			return
		}

		u, err := s.client.User.Query().
			Where(user.IDEQ(userID)).
			Only(c.Request.Context())
		if err != nil {
			if ent.IsNotFound(err) {
				c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "账号不存在或已被删除"))
				c.Abort()
				return
			}
			c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, "校验账号状态失败"))
			c.Abort()
			return
		}

		if !u.IsActive {
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "用户已停用"))
			c.Abort()
			return
		}

		// 用库里的角色覆盖 token 内的快照，下游守卫与业务逻辑拿到的是最新值。
		claims.Roles = []string{string(u.Role)}

		c.Next()
	}
}

// requireEdgeOperator 要求写操作具备 operator 及以上权限。
//
// 挂在 authorized 组级而不是逐条路由：新增写路由时不可能「忘记挂守卫」而
// 默认落入 viewer 权限。读请求（GET/HEAD/OPTIONS）放行，viewer 账号仍可看
// 边端只读数据 —— 工位操作台需要的才是 operator，看板不需要。
//
// 角色权重复用 service.RoleRank：未知角色权重为 0，低于 operator，天然 fail closed。
func (s *EdgeServer) requireEdgeOperator() gin.HandlerFunc {
	minRank := service.RoleRank("operator")

	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}

		claims, ok := currentClaims(c)
		if !ok {
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "无权访问该接口"))
			c.Abort()
			return
		}

		for _, role := range claims.Roles {
			if service.RoleRank(role) >= minRank {
				c.Next()
				return
			}
		}

		log.Printf("event=authz_denied edge_id=%s user_id=%s role=%v method=%s path=%s ip=%s",
			s.edgeID, claims.UserID, claims.Roles,
			c.Request.Method, c.Request.URL.Path, c.ClientIP())
		c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "该操作需要操作员及以上权限"))
		c.Abort()
	}
}

// sanitizeLogField 清洗写进单行日志的未验证输入：
// 换行会被日志采集器当成一条新记录（日志注入），超长用户名则会撑爆整行。
func sanitizeLogField(raw string, max int) string {
	raw = strings.ReplaceAll(raw, "\n", "")
	raw = strings.ReplaceAll(raw, "\r", "")
	if len(raw) > max {
		raw = raw[:max]
	}
	return raw
}

// auditLoginFail 记录登录失败。
//
// 失败时的用户名是未验证输入，仍要记录以便定位撞库，但必须清洗并截断。
// 绝不记录 password / password_hash / token —— 那三者一旦进日志就等于泄露。
//
// IP 只取 TCP 直连地址，不用 c.ClientIP()：gin 默认信任全部代理，X-Forwarded-For
// 可被客户端伪造，采信会让审计日志记下假的来源（白名单本身仍只看 RemoteAddr）。
func (s *EdgeServer) auditLoginFail(c *gin.Context, username, reason string) {
	log.Printf("event=login_fail edge_id=%s username=%q ip=%s reason=%s",
		s.edgeID, sanitizeLogField(username, 50), sourceIPForLog(c.Request), reason)
}

// sourceIPForLog 返回用于审计日志的来源地址。
//
// 与白名单同源（只信 TCP 直连），成功与失败日志口径一致；
// 解析失败时记 unknown，绝不回退到可伪造的 c.ClientIP()。
func sourceIPForLog(r *http.Request) string {
	if addr, ok := loginSourceAddr(r); ok {
		return addr.String()
	}
	return "unknown"
}

// loginSourceAddr 解析 TCP 直连来源地址。
//
// 只读 Request.RemoteAddr，绝不解析 X-Forwarded-For：后者是客户端可伪造的
// 请求头，一旦采信，白名单就变成「自带一个头就能绕过」。边端若部署在反向
// 代理之后，代理那一跳才是它看到的来源，来源限制应由代理负责；本机只对
// 真正直连上来的地址负责。
func loginSourceAddr(r *http.Request) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	// 双栈监听下 IPv4 客户端会以 ::ffff:a.b.c.d 出现，统一回 IPv4 再比对。
	return ap.Addr().Unmap(), true
}

// loginIPAllowed 判断登录请求的来源是否命中白名单。空列表表示不限制。
// RemoteAddr 无法解析时 fail closed：宁可拒绝，也不能在配置了白名单的
// 情况下让一条畸形地址穿过。
func (s *EdgeServer) loginIPAllowed(c *gin.Context) bool {
	s.loginMu.RLock()
	prefixes := s.loginAllowedPrefixes
	s.loginMu.RUnlock()

	if len(prefixes) == 0 {
		return true
	}
	addr, ok := loginSourceAddr(c.Request)
	if !ok {
		return false
	}
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// SetLoginAllowedPrefixes 热更新登录来源白名单（NFR-073）。
//
// 传空切片表示取消限制。调用方必须先用 config.LoginAllowedPrefixes
// 解析校验：这里只接收已校验的前缀，避免运行期走到「解析失败于是放行」。
func (s *EdgeServer) SetLoginAllowedPrefixes(prefixes []netip.Prefix) {
	s.loginMu.Lock()
	s.loginAllowedPrefixes = prefixes
	s.loginMu.Unlock()
}

// handleLogin 登录处理（本地用户验证）
func (s *EdgeServer) handleLogin(c *gin.Context) {
	// 来源 IP 校验必须先于一切账号处理（EDGE-065）：不命中时连用户名
	// 都不需要读，响应与账号是否存在无关，避免把 403 变成枚举通道。
	if !s.loginIPAllowed(c) {
		log.Printf("event=login_ip_denied edge_id=%s ip=%s",
			s.edgeID, sanitizeLogField(c.Request.RemoteAddr, 80))
		c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "登录来源不在允许范围"))
		return
	}

	var req struct {
		Username string `json:"username" binding:"required"`
		Password string `json:"password" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		s.auditLoginFail(c, req.Username, "malformed")
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	u, err := s.userService.ValidateLogin(c.Request.Context(), req.Username, req.Password)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrUserInactive):
			s.auditLoginFail(c, req.Username, "inactive")
			// 与中心 handleLogin 一致：错误体 code 保留服务层的 20004，
			// HTTP 状态仍为 401 —— 登录接口对「身份未证实」统一走 401。
			c.JSON(http.StatusUnauthorized, api.Error(api.CodeForbidden, "用户已停用"))
		case errors.Is(err, service.ErrUserNotFound), errors.Is(err, service.ErrInvalidPassword):
			// 两种失败必须返回逐字节相同的响应。区分它们（即使只差 code）
			// 就等于给攻击者一个用户名枚举接口。
			reason := "bad_password"
			if errors.Is(err, service.ErrUserNotFound) {
				reason = "unknown_user"
			}
			s.auditLoginFail(c, req.Username, reason)
			c.JSON(http.StatusUnauthorized, api.Error(api.CodeUnauthorized, "用户名或密码错误"))
		default:
			s.auditLoginFail(c, req.Username, "db_error")
			c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, "登录失败"))
		}
		return
	}

	token, err := s.jwtAuth.GenerateToken(u.ID.String(), u.Username, []string{string(u.Role)})
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeInternalError, "生成token失败"))
		return
	}

	log.Printf("event=login_success edge_id=%s user_id=%s username=%q role=%s ip=%s",
		s.edgeID, u.ID, sanitizeLogField(u.Username, 50), u.Role, sourceIPForLog(c.Request))

	c.JSON(http.StatusOK, api.Success(gin.H{
		"token": token,
		"user": gin.H{
			"id":        u.ID.String(),
			"username":  u.Username,
			"full_name": u.FullName,
			"role":      string(u.Role),
			"edge_id":   s.edgeID,
		},
	}))
}

// handleSyncUpload 处理数据上传
func (s *EdgeServer) handleSyncUpload(c *gin.Context) {
	resp, err := s.uploader.Upload(c.Request.Context())

	// 已有一次上传在飞行时不排队等待（单次上传最长 30s），直接告知调用方稍后重试。
	// 这不是失败：被跳过的记录仍是 pending。
	if errors.Is(err, edge.ErrUploadInProgress) {
		c.JSON(http.StatusConflict, api.Error(api.CodeServerError, "已有上传任务在进行中，请稍后重试"))
		return
	}

	if err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}

	c.JSON(http.StatusOK, api.Success(resp))
}

// handleSyncDownload 处理数据下载
//
// 拉取 Center 的权威配置（线体、等级字典）并落地到本地。
// 机台名称的报表关联依赖线体主键与 Center 一致 —— 这里的落地沿用
// Center 的 UUID，本地不另行生成。
func (s *EdgeServer) handleSyncDownload(c *gin.Context) {
	result, err := s.syncClient.DownloadData(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}

	c.JSON(http.StatusOK, api.Success(result))
}

// handleSyncResync 重置本地同步状态，触发重传。
//
// mode=failed：把重试超限的记录重置为 pending（回收卡死的积压）
// mode=all：把 synced 记录也一并重置（载荷新增字段后的存量回填）
// table 省略或为空表示全部可采集表。
//
// 未知表名是调用方给的非法值，属客户端错误，返 400 而非 500 ——
// 后者会污染错误率看板，让运维误以为服务坏了。错误消息里保留合法表名清单，
// 对已鉴权的运维是「告诉我合法值」，不是泄露。
// 其余错误（数据库等）才是 500。
//
// 需要显式调用而非自动重试：不给自动化开无限重试的口子，
// failed 的定位是「等人看一眼」，而非数据终点。
func (s *EdgeServer) handleSyncResync(c *gin.Context) {
	var req struct {
		Mode  string `json:"mode" binding:"required,oneof=failed all"`
		Table string `json:"table"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	var (
		n   int
		err error
	)
	switch req.Mode {
	case "failed":
		n, err = s.uploader.ResyncFailed(c.Request.Context(), req.Table)
	case "all":
		n, err = s.uploader.ResyncAll(c.Request.Context(), req.Table)
	}
	if err != nil {
		if errors.Is(err, edge.ErrUnknownTable) {
			c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, err.Error()))
			return
		}
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}

	c.JSON(http.StatusOK, api.Success(gin.H{"reset": n, "mode": req.Mode, "table": req.Table}))
}

// Start 启动服务器
func (s *EdgeServer) Start() error {
	if s.tlsCertFile != "" && s.tlsKeyFile != "" {
		log.Printf("🔐 Edge server starting on %s (HTTPS)", s.server.Addr)
		return s.server.ListenAndServeTLS(s.tlsCertFile, s.tlsKeyFile)
	}
	log.Printf("🚀 Edge server starting on %s", s.server.Addr)
	return s.server.ListenAndServe()
}

// Shutdown 优雅关闭服务器
func (s *EdgeServer) Shutdown(ctx context.Context) error {
	log.Println("⏹️  Shutting down edge server...")
	return s.server.Shutdown(ctx)
}
