package v1

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// AlarmHandler 边端告警查询与人工解除（ADR-16 / CTR-062）。
type AlarmHandler struct {
	svc *service.AlarmService
}

// NewAlarmHandler 创建告警处理器。
func NewAlarmHandler(svc *service.AlarmService) *AlarmHandler {
	return &AlarmHandler{svc: svc}
}

// ListAlarms godoc
// @Summary 查询告警
// @Tags alarms
// @Produce json
// @Param status query string false "状态：active / resolved（不传返回全部）"
// @Param device query string false "设备编码"
// @Success 200 {object} api.Response{data=[]service.AlarmResponse}
// @Router /v1/alarms [get]
func (h *AlarmHandler) ListAlarms(c *gin.Context) {
	rows, err := h.svc.ListAlarms(c.Request.Context(), service.AlarmFilter{
		Status: c.Query("status"),
		Device: c.Query("device"),
		Limit:  100,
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

// ResolveAlarm godoc
// @Summary 人工解除告警
// @Description 条件位已复位但告警未自动解除时的现场补操作
// @Tags alarms
// @Produce json
// @Param id path string true "告警ID"
// @Success 200 {object} api.Response{data=service.AlarmResponse}
// @Failure 404 {object} api.Response
// @Router /v1/alarms/{id}/resolve [post]
func (h *AlarmHandler) ResolveAlarm(c *gin.Context) {
	row, err := h.svc.ResolveByID(c.Request.Context(), c.Param("id"))
	if err != nil {
		if svcErr, ok := err.(*service.ServiceError); ok {
			status := http.StatusBadRequest
			if svcErr.Code == 40001 {
				status = http.StatusNotFound
			}
			c.JSON(status, api.Error(svcErr.Code, svcErr.Message))
			return
		}
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}
	c.JSON(http.StatusOK, api.Success(row))
}
