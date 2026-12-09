package server

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// registerHARoutes 注册 HA 内部接口。
//
// 这些接口能直接改变中心端的读写模式，绝不能暴露给生产网：只允许
// 本机回环调用（SilkGuard 与 center 部署在同一台服务器）。反向代理
// 转发来的请求会因为 ClientIP 不是回环而被拒绝，这是有意的 fail closed。
func (s *CenterServer) registerHARoutes() {
	internal := s.router.Group("/internal")
	internal.Use(haLoopbackOnly())
	internal.GET("/mode", s.handleHAMode)
	internal.POST("/ha/activate", s.handleHAActivate)
	internal.POST("/ha/standby", s.handleHAStandby)
}

// haLoopbackOnly 只放行本机回环来源。
func haLoopbackOnly() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := normalizeIP(c.ClientIP())
		if ip != "127.0.0.1" && ip != "::1" {
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "HA 控制接口只接受本机调用"))
			c.Abort()
			return
		}
		c.Next()
	}
}

// haWriteGuard 在只读模式下拒绝全部写请求（ADR-19 / NFR-061）。
//
// 挂在 /v1 组上而不是逐个路由：新增写接口时不会遗漏。GET/HEAD/OPTIONS
// 放行，看板与查询在备机上仍可服务；登录也是 POST，一并拒绝 —— 备机
// 本就不该接受边端流量，让调用方尽快感知并切到主服务器。
func (s *CenterServer) haWriteGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		if !s.haWritable.Load() {
			c.JSON(http.StatusServiceUnavailable,
				api.Error(api.CodeServerError, "中心端处于待机只读模式，请将请求发往主服务器"))
			c.Abort()
			return
		}
		c.Next()
	}
}

// handleHAMode 返回当前读写模式（GET /internal/mode）。
func (s *CenterServer) handleHAMode(c *gin.Context) {
	mode, role := "RO", "standby"
	if s.haWritable.Load() {
		mode, role = "RW", "active"
	}
	c.JSON(http.StatusOK, api.Success(gin.H{
		"mode": mode,
		"role": role,
	}))
}

// handleHAActivate 切换为读写模式（SilkGuard 提升后调用）。
func (s *CenterServer) handleHAActivate(c *gin.Context) {
	prev := s.haWritable.Swap(true)
	if !prev {
		log.Println("🟢 收到 SilkGuard 激活请求：中心端切换为 RW 模式")
	}
	c.JSON(http.StatusOK, api.Success(gin.H{"success": true, "mode": "RW"}))
}

// handleHAStandby 切换为只读模式（SilkGuard 启动为备机时调用）。
func (s *CenterServer) handleHAStandby(c *gin.Context) {
	prev := s.haWritable.Swap(false)
	if prev {
		log.Println("🟡 收到 SilkGuard 待机请求：中心端切换为 RO 模式，写请求将被拒绝")
	}
	c.JSON(http.StatusOK, api.Success(gin.H{"success": true, "mode": "RO"}))
}

// RecordConfigReload 记录一次配置热更新（NFR-074 配置版本追踪）。
//
// 只记变更键名与内容哈希，不记任何值：配置里可能有口令，
// 审计表只追加、长期留存，写进去就收不回来。
func (s *CenterServer) RecordConfigReload(hash string, applied, needRestart []string) {
	if s == nil || s.auditService == nil {
		return
	}

	entry := service.AuditEntry{
		ActorUsername: "system",
		ActorRole:     "system",
		Action:        "config.reload",
		ResourceType:  "config",
		Result:        "success",
		Method:        "SYSTEM",
		Route:         "/config/watch",
		StatusCode:    http.StatusOK,
		Detail: map[string]any{
			"hash":         hash,
			"applied":      applied,
			"need_restart": needRestart,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.auditService.Record(ctx, &entry); err != nil {
		log.Printf("⚠️  配置变更审计写入失败: %v", err)
	}
}
