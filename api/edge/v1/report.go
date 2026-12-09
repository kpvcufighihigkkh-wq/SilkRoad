package v1

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 落纱统计的区间约束（EDGE-015）。
const (
	// doffingStatsDefaultWindow 缺省统计最近 7 天。
	doffingStatsDefaultWindow = 7 * 24 * time.Hour
	// doffingStatsMaxWindow 单次最多统计 92 天。
	//
	// 边端 SQLite 是单机库，聚合在内存里做；无上限的区间会让一次请求
	// 拉取数月全量落纱，在工位机上直接卡住。
	doffingStatsMaxWindow = 92 * 24 * time.Hour
)

// ReportHandler 边端报表处理器。
//
// 与中心报表的分工：边端只统计本机产生的数据（落纱计数），
// 不读 Center 同步下来的数据，也不做跨边端汇总。
type ReportHandler struct {
	reportService *service.ReportService
}

// NewReportHandler 创建边端报表处理器。
func NewReportHandler(reportService *service.ReportService) *ReportHandler {
	return &ReportHandler{reportService: reportService}
}

// DoffingStats godoc
// @Summary 落纱计数统计（按日/产线/操作员）
// @Tags reports
// @Produce json
// @Param start query string false "区间起点（RFC3339，默认 7 天前）"
// @Param end query string false "区间终点（RFC3339，默认当前）"
// @Param group_by query string false "分组维度：day/line/operator" default(day)
// @Success 200 {object} api.Response{data=service.DoffingStatsResponse}
// @Failure 400 {object} api.ErrorResponse
// @Router /v1/reports/doffing-stats [get]
func (h *ReportHandler) DoffingStats(c *gin.Context) {
	start, end, err := parseDoffingStatsRange(c.Query("start"), c.Query("end"), time.Now())
	if err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeInvalidParams, err.Error()))
		return
	}

	groupBy := c.DefaultQuery("group_by", service.DoffingGroupByDay)
	resp, err := h.reportService.DoffingStats(c.Request.Context(), start, end, groupBy)
	if err != nil {
		if _, ok := err.(*service.ServiceError); ok {
			c.JSON(http.StatusBadRequest, api.Error(api.CodeInvalidParams, err.Error()))
			return
		}
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}
	c.JSON(http.StatusOK, api.Success(resp))
}

// parseDoffingStatsRange 解析并校验统计区间。
//
// 两端都可省略：end 缺省为 now，start 缺省为 end 向前 7 天。
// 非法时间、倒置区间与超长区间都按参数错误拒绝，而不是静默修正 ——
// 猜一个区间会让报表数字与调用方的预期不一致。
func parseDoffingStatsRange(startRaw, endRaw string, now time.Time) (time.Time, time.Time, error) {
	end := now
	if endRaw != "" {
		t, err := time.Parse(time.RFC3339, endRaw)
		if err != nil {
			return time.Time{}, time.Time{}, errInvalidRange("end 必须是 RFC3339 时间")
		}
		end = t
	}

	start := end.Add(-doffingStatsDefaultWindow)
	if startRaw != "" {
		t, err := time.Parse(time.RFC3339, startRaw)
		if err != nil {
			return time.Time{}, time.Time{}, errInvalidRange("start 必须是 RFC3339 时间")
		}
		start = t
	}

	if !start.Before(end) {
		return time.Time{}, time.Time{}, errInvalidRange("start 必须早于 end")
	}
	if end.Sub(start) > doffingStatsMaxWindow {
		return time.Time{}, time.Time{}, errInvalidRange("统计区间不能超过 92 天")
	}
	return start, end, nil
}

type rangeError string

func (e rangeError) Error() string { return string(e) }

func errInvalidRange(msg string) error { return rangeError(msg) }
