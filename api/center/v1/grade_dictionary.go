package v1

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// GradeDictionaryHandler 等级字典管理处理器（Center 侧，仅 admin）。
//
// 与 GradeHandler 分开：那个是 /v1/grades 质检记录查询（全角色可读），
// 本 handler 管的是「等级定义」字典，是 base-data 下发内容的写入口。
type GradeDictionaryHandler struct {
	gradeDictionaryService *service.GradeDictionaryService
}

// NewGradeDictionaryHandler 创建等级字典管理处理器
func NewGradeDictionaryHandler(svc *service.GradeDictionaryService) *GradeDictionaryHandler {
	return &GradeDictionaryHandler{gradeDictionaryService: svc}
}

// respondGradeDictionaryError 把服务层错误映射为 HTTP 响应。
//
// 40003（data conflict）必须回 409：前端/运维按状态码区分「重复提交」与
// 「服务端故障」，挤进 400/500 会让重复编码看起来像参数错误或 Center 坏了。
func respondGradeDictionaryError(c *gin.Context, err error) {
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

// ListGradeDefinitions godoc
// @Summary 查询等级定义字典
// @Tags grade-definitions
// @Produce json
// @Param grade_type query string false "等级类型：sorting / weight / final / vision / knitting"
// @Param is_active query string false "是否启用：true / false（不传返回全部）"
// @Success 200 {object} api.Response{data=[]service.GradeDefinitionResponse}
// @Router /v1/grade-definitions [get]
func (h *GradeDictionaryHandler) ListGradeDefinitions(c *gin.Context) {
	filter := service.GradeDefinitionFilter{GradeType: c.Query("grade_type")}

	// is_active 三态：不传 = 不过滤；true/false = 过滤。
	// 只接受这两个字面量，其余一律 400 —— 静默忽略非法值会让管理界面
	// 误以为「筛选生效了」，看到的却仍是全量数据。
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

	rows, err := h.gradeDictionaryService.ListGradeDefinitions(c.Request.Context(), filter)
	if err != nil {
		respondGradeDictionaryError(c, err)
		return
	}

	c.JSON(http.StatusOK, api.Success(rows))
}

// CreateGradeDefinition godoc
// @Summary 创建等级定义
// @Tags grade-definitions
// @Accept json
// @Produce json
// @Param body body service.CreateGradeDefinitionRequest true "等级定义"
// @Success 200 {object} api.Response{data=service.GradeDefinitionResponse}
// @Failure 400 {object} api.Response
// @Failure 409 {object} api.Response
// @Router /v1/grade-definitions [post]
func (h *GradeDictionaryHandler) CreateGradeDefinition(c *gin.Context) {
	var req service.CreateGradeDefinitionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	row, err := h.gradeDictionaryService.CreateGradeDefinition(c.Request.Context(), &req)
	if err != nil {
		respondGradeDictionaryError(c, err)
		return
	}

	c.JSON(http.StatusOK, api.Success(row))
}

// UpdateGradeDefinition godoc
// @Summary 更新等级定义（不改 grade_type / grade_code；停用用 is_active=false）
// @Tags grade-definitions
// @Accept json
// @Produce json
// @Param id path string true "等级定义ID"
// @Param body body service.UpdateGradeDefinitionRequest true "更新信息"
// @Success 200 {object} api.Response{data=service.GradeDefinitionResponse}
// @Failure 400 {object} api.Response
// @Failure 404 {object} api.Response
// @Router /v1/grade-definitions/{id} [put]
func (h *GradeDictionaryHandler) UpdateGradeDefinition(c *gin.Context) {
	var req service.UpdateGradeDefinitionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	row, err := h.gradeDictionaryService.UpdateGradeDefinition(c.Request.Context(), c.Param("id"), &req)
	if err != nil {
		respondGradeDictionaryError(c, err)
		return
	}

	c.JSON(http.StatusOK, api.Success(row))
}
