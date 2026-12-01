package v1

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// AuditLogHandler 操作审计查询处理器（Center 侧，仅 admin）。
//
// 只提供读取：审计是只追加的记录，任何修改/删除入口都会让历史不可信。
// 保留期清理由后台任务按配置执行，不暴露为 HTTP 接口。
type AuditLogHandler struct {
	auditService *service.AuditService
}

// NewAuditLogHandler 创建审计查询处理器
func NewAuditLogHandler(svc *service.AuditService) *AuditLogHandler {
	return &AuditLogHandler{auditService: svc}
}

// ListAuditLogs godoc
// @Summary 查询操作审计日志
// @Tags audit-logs
// @Produce json
// @Param from query string false "起始时间（RFC3339，含）"
// @Param to query string false "结束时间（RFC3339，含）"
// @Param actor_id query string false "操作者用户ID"
// @Param action query string false "业务动作，如 user.create"
// @Param resource_type query string false "资源类型，如 user"
// @Param result query string false "结果：success / failed"
// @Param page query int false "页码（默认 1）"
// @Param page_size query int false "每页条数（默认 20，上限 200）"
// @Success 200 {object} api.PaginatedResponse{data=[]service.AuditLogResponse}
// @Failure 400 {object} api.Response
// @Router /v1/audit-logs [get]
func (h *AuditLogHandler) ListAuditLogs(c *gin.Context) {
	page, pageSize := api.ParsePagination(c.Query("page"), c.Query("page_size"))

	filter := service.AuditFilter{
		ActorID:      c.Query("actor_id"),
		Action:       c.Query("action"),
		ResourceType: c.Query("resource_type"),
		Result:       c.Query("result"),
	}

	// 时间参数只接受 RFC3339：静默忽略无法解析的值会让调用方以为过滤生效，
	// 实际拿到的却是全量数据 —— 在审计场景里这等于看错时间范围。
	for name, target := range map[string]**time.Time{"from": &filter.From, "to": &filter.To} {
		raw := c.Query(name)
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError,
				name+" 必须是 RFC3339 时间（如 2026-11-30T10:00:00+08:00）"))
			return
		}
		*target = &t
	}

	rows, total, err := h.auditService.List(c.Request.Context(), filter, page, pageSize)
	if err != nil {
		respondAuditError(c, err)
		return
	}

	c.JSON(http.StatusOK, api.PageSuccess(rows, page, pageSize, total))
}

// respondAuditError 把服务层错误映射为 HTTP 响应。
func respondAuditError(c *gin.Context, err error) {
	if svcErr, ok := err.(*service.ServiceError); ok {
		c.JSON(http.StatusBadRequest, api.Error(svcErr.Code, svcErr.Message))
		return
	}
	c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, "查询审计日志失败"))
}
