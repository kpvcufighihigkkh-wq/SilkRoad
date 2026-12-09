package server

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// handleOTACheck 返回该边端应执行的更新（CTR-085 / EDGE-087）。
//
// current_version 由边端上报，同时用于版本比较与设备版本登记：
// 只有真正跑着的边端才会调这个接口，因此它是比注册时手填更可靠的来源。
func (s *CenterServer) handleOTACheck(c *gin.Context) {
	edgeRow, err := authenticateEdge(c, s.edgeService)
	if err != nil {
		return // authenticateEdge 已写响应
	}

	ctx := c.Request.Context()
	current := strings.TrimSpace(c.Query("current_version"))
	if err := s.edgeService.UpdateVersion(ctx, edgeRow.EdgeCode, current); err != nil {
		log.Printf("⚠️  记录设备版本失败 %s: %v", edgeRow.EdgeCode, err)
	}

	info, err := s.otaService.CheckUpdate(ctx, edgeRow.EdgeCode, current)
	if err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, "查询更新失败"))
		return
	}

	// info 为 nil 时 data 为 null：边端据此判断「无更新」。
	c.JSON(http.StatusOK, api.Success(info))
}

// handleOTADownload 下发版本包文件（CTR-086 / EDGE-088）。
//
// 只有被下发过该版本的边端才能下载：已注册不等于可拉取全部历史包。
// 用 c.File 而不是自己 io.Copy：net/http 的 ServeFile 自带 Range 支持，
// 断点续传与断网重试都依赖它。
func (s *CenterServer) handleOTADownload(c *gin.Context) {
	edgeRow, err := authenticateEdge(c, s.edgeService)
	if err != nil {
		return
	}

	release, path, err := s.otaService.OpenReleaseForEdge(
		c.Request.Context(), edgeRow.EdgeCode, c.Param("version"))
	if err != nil {
		switch {
		case errors.Is(err, service.ErrOTAReleaseNotFound):
			c.JSON(http.StatusNotFound, api.Error(api.CodeNotFound, "版本包不存在"))
		case errors.Is(err, service.ErrOTAReleaseForbidden):
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "该边端未被下发此版本"))
		default:
			log.Printf("⚠️  OTA 下载失败 %s/%s: %v", edgeRow.EdgeCode, c.Param("version"), err)
			c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, "版本包不可用"))
		}
		return
	}

	// 哈希与大小放在响应头里：边端边下边校验，不必等响应体结束才知道对错。
	c.Header("X-OTA-SHA256", release.Sha256)
	c.Header("X-OTA-Size", strconv.FormatInt(release.Size, 10))
	c.File(path)
}

// handleOTAStatus 接收边端上报的任务状态（CTR-086）。
func (s *CenterServer) handleOTAStatus(c *gin.Context) {
	edgeRow, err := authenticateEdge(c, s.edgeService)
	if err != nil {
		return
	}

	var req struct {
		Status  string `json:"status" binding:"required"`
		Message string `json:"message"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, "参数错误"))
		return
	}

	task, err := s.otaService.ReportTaskStatus(
		c.Request.Context(), c.Param("task"), edgeRow.EdgeCode, req.Status, req.Message)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrOTATaskNotFound):
			c.JSON(http.StatusNotFound, api.Error(api.CodeNotFound, "更新任务不存在"))
		case errors.Is(err, service.ErrOTATaskForbidden):
			c.JSON(http.StatusForbidden, api.Error(api.CodeForbidden, "任务不属于该设备"))
		default:
			var svcErr *service.ServiceError
			if errors.As(err, &svcErr) {
				status := http.StatusBadRequest
				if svcErr.Code == 40003 {
					status = http.StatusConflict
				}
				c.JSON(status, api.Error(svcErr.Code, svcErr.Message))
				return
			}
			log.Printf("⚠️  OTA 状态上报失败 %s/%s: %v", edgeRow.EdgeCode, c.Param("id"), err)
			c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, "状态更新失败"))
		}
		return
	}

	c.JSON(http.StatusOK, api.Success(task))
}
