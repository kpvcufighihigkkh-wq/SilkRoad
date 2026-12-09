package v1

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// EdgeDefectCodeHandler 边端缺陷代码查询（只读）。
//
// 字典由 Center 维护并经 base-data 下发，边端只读不写。
// 只返回启用项：停用的编码不应再出现在工位选择器里。
type EdgeDefectCodeHandler struct {
	svc *service.DefectCodeService
}

// NewEdgeDefectCodeHandler 创建边端缺陷代码处理器。
func NewEdgeDefectCodeHandler(svc *service.DefectCodeService) *EdgeDefectCodeHandler {
	return &EdgeDefectCodeHandler{svc: svc}
}

// ListDefectCodes godoc
// @Summary 查询启用的缺陷代码
// @Tags defect-codes
// @Produce json
// @Success 200 {object} api.Response{data=[]service.DefectCodeResponse}
// @Router /v1/defect-codes [get]
func (h *EdgeDefectCodeHandler) ListDefectCodes(c *gin.Context) {
	active := true
	rows, err := h.svc.ListDefectCodes(c.Request.Context(), service.DefectCodeFilter{IsActive: &active})
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}
	c.JSON(http.StatusOK, api.Success(rows))
}
