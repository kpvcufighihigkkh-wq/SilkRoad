package v1

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// OTAHandler 中心端版本包与下发任务管理（ADR-22 / CTR-080 ~ CTR-083）。
//
// 只有管理员能上传版本包、创建下发任务；边端的下载与状态上报走
// /v1/edges/:code/ota/* 设备路由，与本处理器分开。
type OTAHandler struct {
	svc *service.OTAService
}

// NewOTAHandler 创建 OTA 管理处理器。
func NewOTAHandler(svc *service.OTAService) *OTAHandler {
	return &OTAHandler{svc: svc}
}

// UploadRelease godoc
// @Summary 上传边端更新包
// @Tags ota
// @Accept multipart/form-data
// @Produce json
// @Param version formData string true "语义化版本号，如 1.2.3"
// @Param file formData file true "版本包文件"
// @Param notes formData string false "发布说明"
// @Success 200 {object} api.Response{data=service.OTAReleaseResponse}
// @Router /v1/ota/releases [post]
func (h *OTAHandler) UploadRelease(c *gin.Context) {
	// 先限制请求体大小：畸形/恶意上传在解析 multipart 之前就被拒绝。
	// 多留 1 MiB 给表单边界与其它字段。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, service.MaxReleaseUploadSize+(1<<20))

	fileHeader, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "缺少版本包文件（form 字段 file）"))
		return
	}

	createdBy := ""
	if claims, ok := claimsFromContext(c); ok && claims != nil {
		createdBy = claims.Username
	}

	src, err := fileHeader.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "无法读取上传文件"))
		return
	}
	defer src.Close()

	resp, err := h.svc.UploadRelease(c.Request.Context(), service.OTAUploadInput{
		Version:   c.PostForm("version"),
		FileName:  fileHeader.Filename,
		Signature: c.PostForm("signature"),
		Notes:     c.PostForm("notes"),
		CreatedBy: createdBy,
		Reader:    src,
	})
	if err != nil {
		writeOTAServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(resp))
}

// ListReleases godoc
// @Summary 查询版本包列表
// @Tags ota
// @Produce json
// @Success 200 {object} api.Response{data=[]service.OTAReleaseResponse}
// @Router /v1/ota/releases [get]
func (h *OTAHandler) ListReleases(c *gin.Context) {
	rows, err := h.svc.ListReleases(c.Request.Context())
	if err != nil {
		writeOTAServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(rows))
}

// CreateTasks godoc
// @Summary 为版本包创建下发任务
// @Tags ota
// @Produce json
// @Param id path string true "版本包ID"
// @Param body body object true "{\"edge_codes\":[\"edge-001\"],\"forced\":false}"
// @Success 200 {object} api.Response{data=[]service.OTATaskResponse}
// @Router /v1/ota/releases/{id}/tasks [post]
func (h *OTAHandler) CreateTasks(c *gin.Context) {
	var req struct {
		EdgeCodes []string `json:"edge_codes"`
		Forced    bool     `json:"forced"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	createdBy := ""
	if claims, ok := claimsFromContext(c); ok && claims != nil {
		createdBy = claims.Username
	}

	rows, err := h.svc.CreateUpdateTasks(c.Request.Context(), service.CreateTasksRequest{
		ReleaseID: c.Param("id"),
		EdgeCodes: req.EdgeCodes,
		Forced:    req.Forced,
		CreatedBy: createdBy,
	})
	if err != nil {
		writeOTAServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(rows))
}

// ListTasks godoc
// @Summary 查询下发任务
// @Tags ota
// @Produce json
// @Param release_id query string false "版本包ID"
// @Param edge_code query string false "边端编码"
// @Param status query string false "任务状态"
// @Param limit query int false "返回条数上限（默认 100，最大 500）"
// @Success 200 {object} api.Response{data=[]service.OTATaskResponse}
// @Router /v1/ota/tasks [get]
func (h *OTAHandler) ListTasks(c *gin.Context) {
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 500 {
			c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "limit 必须是 1..500 的整数"))
			return
		}
		limit = v
	}

	rows, err := h.svc.ListTasks(c.Request.Context(), service.OTATaskFilter{
		ReleaseID: c.Query("release_id"),
		EdgeCode:  c.Query("edge_code"),
		Status:    c.Query("status"),
		Limit:     limit,
	})
	if err != nil {
		writeOTAServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(rows))
}

// ListTaskEvents godoc
// @Summary 查询更新任务的状态轨迹
// @Tags ota
// @Produce json
// @Param id path string true "任务ID"
// @Success 200 {object} api.Response{data=[]service.OTATaskEventResponse}
// @Router /v1/ota/tasks/{id}/events [get]
func (h *OTAHandler) ListTaskEvents(c *gin.Context) {
	rows, err := h.svc.ListTaskEvents(c.Request.Context(), c.Param("id"))
	if err != nil {
		writeOTAServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, api.Success(rows))
}

// writeOTAServiceError 把 OTA 服务的错误映射为 HTTP 状态码。
func writeOTAServiceError(c *gin.Context, err error) {
	var svcErr *service.ServiceError
	if errors.As(err, &svcErr) {
		status := http.StatusBadRequest
		switch svcErr.Code {
		case 40001:
			status = http.StatusNotFound
		case 40002, 40003:
			status = http.StatusConflict
		case 40004:
			status = http.StatusForbidden
		}
		c.JSON(status, api.Error(svcErr.Code, svcErr.Message))
		return
	}
	// 文件系统/数据库故障：不把内部路径回显给客户端。
	c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, "OTA 操作失败"))
}
