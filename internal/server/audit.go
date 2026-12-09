package server

import (
	"context"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/api/middleware"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// auditAction 一条写路由对应的业务动作。
//
// 用独立结构而不是从 action 名里切前缀：resource_type 是检索维度，
// 不应该跟动作名的命名习惯绑定（例如 user.login 的资源类型是 user，
// 但将来 permission.grant 可能既不是 permission 也不是 grant）。
type auditAction struct {
	Action       string
	ResourceType string
}

// auditRouteActions 全部受审计写路由的登记表：key 为 "METHOD 路由模板"。
//
// 这是「哪些写操作必须留痕」的唯一事实来源：中间件按它决定是否记录，
// 不变量测试按它检查活路由表是否有遗漏。新增写路由时两处都会立刻暴露 ——
// 忘记登记时测试变红，登记了不存在的路由时测试同样变红（双向漂移）。
//
// 登录（POST /v1/login）在这里占位但**不经过中间件**：它位于公开组、
// 没有 claims，由 handleLogin 显式记录；占位是为了让覆盖面检查能识别它。
//
// 刻意不登记：POST /v1/edges/:code/upload（设备身份、高频，edge_events 已逐条
// 留痕）、/v1/edges/:code/base-data（只读）、全部 GET、/health。
var auditRouteActions = map[string]auditAction{
	"POST /v1/login":                   {Action: "user.login", ResourceType: "user"},
	"POST /v1/grade-definitions":       {Action: "grade.create", ResourceType: "grade"},
	"PUT /v1/grade-definitions/:id":    {Action: "grade.update", ResourceType: "grade"},
	"POST /v1/defect-codes":            {Action: "defect_code.create", ResourceType: "defect_code"},
	"PUT /v1/defect-codes/:id":         {Action: "defect_code.update", ResourceType: "defect_code"},
	"POST /v1/users":                   {Action: "user.create", ResourceType: "user"},
	"PUT /v1/users/:id":                {Action: "user.update", ResourceType: "user"},
	"DELETE /v1/users/:id":             {Action: "user.delete", ResourceType: "user"},
	"PUT /v1/users/:id/password/reset": {Action: "user.password_reset", ResourceType: "user"},
	"PUT /v1/users/:id/password":       {Action: "user.password_change", ResourceType: "user"},
	"POST /v1/edges":                   {Action: "edge.create", ResourceType: "edge"},
	"POST /v1/edges/:code/token":       {Action: "edge.token_issue", ResourceType: "edge"},
	"POST /v1/ota/releases":            {Action: "ota.release_upload", ResourceType: "ota"},
	"POST /v1/ota/releases/:id/tasks":  {Action: "ota.task_create", ResourceType: "ota"},
}

// lookupAuditRoute 查询写路由对应的审计动作。GET 等非写方法一律不命中。
func lookupAuditRoute(method, route string) (auditAction, bool) {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return auditAction{}, false
	}
	spec, ok := auditRouteActions[method+" "+route]
	return spec, ok
}

// auditWrites 记录 authorized 组内写操作的审计中间件。
//
// 挂载位置必须在 jwtMiddleware 之后、requireUserPrincipal/requireActiveUser/
// requireRole 之前：这样「设备凭证越权」「停用账号」「角色不足」三类拒绝
// 都发生在 c.Next() 内部，中间件能从 c.Writer.Status() 读到真实的 401/403
// 并落库。挂在守卫之后时，这些拒绝根本到不了中间件，审计就只剩成功记录。
//
// 只记 POST/PUT/PATCH/DELETE 且登记过的路由；GET 与设备上传不产生噪声。
func (s *CenterServer) auditWrites() gin.HandlerFunc {
	return func(c *gin.Context) {
		spec, ok := lookupAuditRoute(c.Request.Method, c.FullPath())
		if !ok {
			c.Next()
			return
		}

		c.Next() // 先让业务与守卫执行，之后才能拿到最终状态码

		status := c.Writer.Status()
		entry := service.AuditEntry{
			Action:       spec.Action,
			ResourceType: spec.ResourceType,
			ResourceID:   auditResourceID(c),
			Method:       c.Request.Method,
			Route:        c.FullPath(),
			StatusCode:   status,
			Result:       auditResult(status),
			IP:           truncateUTF8(c.ClientIP(), 64),
			UserAgent:    truncateUTF8(c.GetHeader("User-Agent"), 255),
		}
		applyAuditClaims(&entry, c)

		s.recordAudit(&entry)
	}
}

// auditResourceID 取路径参数作为资源 ID。
//
// 创建类操作（POST /v1/users）不读响应体，拿不到新资源 ID，返回空串 ——
// 这是本批的已知精度上限；不臆造 ID 比填一个错的更有价值。
func auditResourceID(c *gin.Context) string {
	if id := c.Param("id"); id != "" {
		return truncateUTF8(id, 64)
	}
	if code := c.Param("code"); code != "" {
		return truncateUTF8(code, 64)
	}
	return ""
}

// applyAuditClaims 从 gin 上下文读取调用者身份。
//
// 拒绝类请求同样能读到 claims（jwtMiddleware 已放行签名校验），因此 403
// 记录里也有操作者。设备凭证的 UserID 不是合法 UUID，actor_id 留空。
func applyAuditClaims(entry *service.AuditEntry, c *gin.Context) {
	raw, exists := c.Get(string(middleware.ClaimsKey))
	if !exists {
		return
	}
	claims, ok := raw.(*middleware.JWTClaims)
	if !ok || claims == nil {
		return
	}

	entry.ActorUsername = sanitizeAuditText(claims.Username, 50)
	entry.ActorRole = truncateUTF8(primaryAuditRole(claims.Roles), 20)
	if id, err := uuid.Parse(claims.UserID); err == nil {
		entry.ActorID = &id
	}
}

// primaryAuditRole 取最高权重角色；全部未知时退回第一个。
//
// 不用 strings.Join：actor_role 列只有 20 字节，多角色逗号拼接会超长，
// 而审计关心的是「以什么身份做了这件事」，最高权角色才是有效信息。
func primaryAuditRole(roles []string) string {
	best, bestRank := "", 0
	for _, r := range roles {
		if rank := service.RoleRank(r); rank > bestRank {
			best, bestRank = r, rank
		}
	}
	if best == "" && len(roles) > 0 {
		best = roles[0]
	}
	return best
}

// recordLoginAudit 显式记录一次登录尝试。
//
// 登录在公开组、没有 claims，无法复用 auditWrites；但失败原因码只有
// handler 知道，所以在这里单独写。密码不在参数里，物理上不可能入表。
func (s *CenterServer) recordLoginAudit(c *gin.Context, username, userID, role, reason string, status int) {
	route := c.FullPath()
	if route == "" {
		route = "/v1/login"
	}
	spec := auditRouteActions["POST /v1/login"]

	entry := service.AuditEntry{
		ActorUsername: sanitizeAuditText(username, 50),
		ActorRole:     truncateUTF8(role, 20),
		Action:        spec.Action,
		ResourceType:  spec.ResourceType,
		Method:        c.Request.Method,
		Route:         route,
		StatusCode:    status,
		Result:        auditResult(status),
		IP:            truncateUTF8(c.ClientIP(), 64),
		UserAgent:     truncateUTF8(c.GetHeader("User-Agent"), 255),
	}
	if id, err := uuid.Parse(userID); err == nil {
		entry.ActorID = &id
	}
	if reason != "" {
		entry.Detail = map[string]any{"reason": reason}
	}

	s.recordAudit(&entry)
}

// recordAudit 写入审计（fail-open）。
//
// 用 Background 而非 Request.Context：客户端断开、上传超时、浏览器关闭
// 都不应让「业务已经执行、审计却缺失」。2 秒上限保证库故障时只拖慢一次
// 请求，而不是无限等待；失败只记日志，绝不回滚或改变业务响应。
func (s *CenterServer) recordAudit(entry *service.AuditEntry) {
	if s == nil || s.auditService == nil || entry == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if _, err := s.auditService.Record(ctx, entry); err != nil {
		log.Printf("⚠️  审计写入失败 action=%s route=%s: %v", entry.Action, entry.Route, err)
	}
}

// auditResult 把 HTTP 状态码映射为 success/failed。
func auditResult(status int) string {
	if status >= http.StatusBadRequest {
		return "failed"
	}
	return "success"
}

// sanitizeAuditText 清洗入表的自由文本（用户名、UA、IP）。
//
// 去掉全部控制字符：用户名来自请求体，直接入库会让换行伪造出「额外日志行」，
// 日志查看器与导出工具都可能被误导。之后按字节截断到 schema 的 MaxLen ——
// ent 的 MaxLen 用 len() 校验，按 rune 截断中文仍可能超限。
func sanitizeAuditText(raw string, maxBytes int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return truncateUTF8(strings.TrimSpace(b.String()), maxBytes)
}

// truncateUTF8 按字节上限截断，且不切坏多字节字符。
//
// 直接 s[:n] 可能把中文切成半个 rune：数据库驱动会拒绝该值，
// 于是一条正常请求的审计因为一个超长 UA 而整体丢失。
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// defaultAuditRetention 审计默认保留 90 天。
//
// 保留期必须存在：审计表只追加，写路由的每一次成功与拒绝都会增行，
// 不清理时最终会拖慢所有带 action/时间索引的查询。
const defaultAuditRetention = 90 * 24 * time.Hour

// auditRetentionInterval 保留期清理的执行间隔：每天一次足够。
// 清理不是实时需求，更频繁只会增加无谓的 DELETE。
const auditRetentionInterval = 24 * time.Hour

// AuditRetentionFromEnv 读取 AUDIT_RETENTION_DAYS。
//
// 非法值与非正值回退默认 90 天，而不是「0 = 不清理」：误把清理关掉时
// 表会无声增长，而回退默认值最多多保留一段时间，风险小得多。
func AuditRetentionFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("AUDIT_RETENTION_DAYS"))
	if raw == "" {
		return defaultAuditRetention
	}

	days, err := strconv.Atoi(raw)
	if err != nil || days <= 0 {
		log.Printf("⚠️  AUDIT_RETENTION_DAYS=%q 非法，回退到 %d 天", raw, int(defaultAuditRetention/(24*time.Hour)))
		return defaultAuditRetention
	}
	return time.Duration(days) * 24 * time.Hour
}

// StartAuditRetention 启动后台保留期清理。
//
// 由 cmd/center-server 显式调用，**不在 NewCenterServer 内自动启动**：
// 单测大量装配生产路由，若构造即起 ticker，每条用例都会带一个后台写入
// goroutine，既污染测试库也让「测试无副作用」不再成立。
func (s *CenterServer) StartAuditRetention(ctx context.Context, retention time.Duration) {
	if s == nil || s.auditService == nil || retention <= 0 {
		return
	}

	go func() {
		ticker := time.NewTicker(auditRetentionInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cutoff := time.Now().Add(-retention)
				purgeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				n, err := s.auditService.PurgeBefore(purgeCtx, cutoff)
				cancel()

				if err != nil {
					log.Printf("⚠️  审计保留期清理失败（cutoff=%s）: %v", cutoff.Format(time.RFC3339), err)
					continue
				}
				if n > 0 {
					log.Printf("🧹 已清理 %d 条过期审计（早于 %s）", n, cutoff.Format(time.RFC3339))
				}
			}
		}
	}()
}
