package v1

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// DefectCodeHandler 缺陷代码字典管理处理器（Center 侧，仅 admin）。
//
// 字典经 base-data 下发到每台边端，因此写入口只对管理员开放。
type DefectCodeHandler struct {
	svc *service.DefectCodeService
}

// NewDefectCodeHandler 创建缺陷代码处理器。
func NewDefectCodeHandler(svc *service.DefectCodeService) *DefectCodeHandler {
	return &DefectCodeHandler{svc: svc}
}

func respondDefectCodeError(c *gin.Context, err error) {
	svcErr, ok := err.(*service.ServiceError)
	if !ok {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}

	status := http.StatusBadRequest
	switch svcErr.Code {
	case api.CodeNotFound:
		status = http.StatusNotFound
	case api.CodeDataConflict:
		status = http.StatusConflict
	}
	c.JSON(status, api.Error(svcErr.Code, svcErr.Message))
}

// ListDefectCodes godoc
// @Summary 查询缺陷代码字典
// @Tags defect-codes
// @Produce json
// @Param category query string false "缺陷分类"
// @Param is_active query string false "是否启用：true / false（不传返回全部）"
// @Success 200 {object} api.Response{data=[]service.DefectCodeResponse}
// @Router /v1/defect-codes [get]
func (h *DefectCodeHandler) ListDefectCodes(c *gin.Context) {
	filter := service.DefectCodeFilter{Category: c.Query("category")}
	switch raw := c.Query("is_active"); raw {
	case "":
	case "true":
		v := true
		filter.IsActive = &v
	case "false":
		v := false
		filter.IsActive = &v
	default:
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "is_active 只接受 true / false"))
		return
	}

	rows, err := h.svc.ListDefectCodes(c.Request.Context(), filter)
	if err != nil {
		respondDefectCodeError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(rows))
}

// CreateDefectCode godoc
// @Summary 创建缺陷代码
// @Tags defect-codes
// @Accept json
// @Produce json
// @Param body body service.CreateDefectCodeRequest true "缺陷代码"
// @Success 200 {object} api.Response{data=service.DefectCodeResponse}
// @Failure 400 {object} api.Response
// @Failure 409 {object} api.Response
// @Router /v1/defect-codes [post]
func (h *DefectCodeHandler) CreateDefectCode(c *gin.Context) {
	var req service.CreateDefectCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	row, err := h.svc.CreateDefectCode(c.Request.Context(), &req)
	if err != nil {
		respondDefectCodeError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(row))
}

// UpdateDefectCode godoc
// @Summary 更新缺陷代码（不改 code；停用用 is_active=false）
// @Tags defect-codes
// @Accept json
// @Produce json
// @Param id path string true "缺陷代码ID"
// @Param body body service.UpdateDefectCodeRequest true "更新信息"
// @Success 200 {object} api.Response{data=service.DefectCodeResponse}
// @Failure 400 {object} api.Response
// @Failure 404 {object} api.Response
// @Router /v1/defect-codes/{id} [put]
func (h *DefectCodeHandler) UpdateDefectCode(c *gin.Context) {
	var req service.UpdateDefectCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	row, err := h.svc.UpdateDefectCode(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		respondDefectCodeError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(row))
}
