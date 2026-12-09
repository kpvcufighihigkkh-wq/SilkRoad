package v1

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// CenterAlarmHandler 中心端告警历史查询（CTR-062，只读）。
//
// 告警由边端产生并上传，Center 不提供触发或解除入口：解除是现场动作，
// 必须在边端完成，否则两边状态会各说各话。
type CenterAlarmHandler struct {
	svc *service.AlarmService
}

// NewCenterAlarmHandler 创建中心端告警查询处理器。
func NewCenterAlarmHandler(svc *service.AlarmService) *CenterAlarmHandler {
	return &CenterAlarmHandler{svc: svc}
}

// ListAlarms godoc
// @Summary 查询告警历史（中心端）
// @Tags alarms
// @Produce json
// @Param status query string false "状态：active / resolved（不传返回全部）"
// @Param device query string false "设备编码"
// @Param limit query int false "返回条数上限（默认 100，最大 500）"
// @Success 200 {object} api.Response{data=[]service.AlarmResponse}
// @Router /v1/alarms [get]
func (h *CenterAlarmHandler) ListAlarms(c *gin.Context) {
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 500 {
			c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "limit 必须是 1..500 的整数"))
			return
		}
		limit = v
	}

	rows, err := h.svc.ListAlarms(c.Request.Context(), service.AlarmFilter{
		Status: c.Query("status"),
		Device: c.Query("device"),
		Limit:  limit,
	})
	if err != nil {
		if svcErr, ok := err.(*service.ServiceError); ok {
			c.JSON(http.StatusBadRequest, api.Error(svcErr.Code, svcErr.Message))
			return
		}
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}
	c.JSON(http.StatusOK, api.Success(rows))
}
