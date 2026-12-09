package v1

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/edge/sorting"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// SortingHandler 自动分拣决策（EDGE-022）。
//
// 只提供决策查询：执行机构协议未提供，硬件动作由后续执行器集成完成。
// 未配置 EDGE_SORTING_FILE 时接口返回 503，而不是给一个猜的分区。
type SortingHandler struct {
	sorting *sorting.Service
	bobbin  *service.BobbinService
}

// NewSortingHandler 创建分拣决策处理器。
func NewSortingHandler(svc *sorting.Service, bobbin *service.BobbinService) *SortingHandler {
	return &SortingHandler{sorting: svc, bobbin: bobbin}
}

// ListZones godoc
// @Summary 查询分拣分区配置
// @Tags sorting
// @Produce json
// @Success 200 {object} api.Response{data=[]sorting.Zone}
// @Router /v1/sorting/zones [get]
func (h *SortingHandler) ListZones(c *gin.Context) {
	if h.sorting == nil {
		c.JSON(http.StatusServiceUnavailable, api.Error(api.CodeServerError, "本边端未配置自动分拣（EDGE_SORTING_FILE 为空）"))
		return
	}
	c.JSON(http.StatusOK, api.Success(h.sorting.Zones()))
}

// BobbinDecision godoc
// @Summary 按丝锭等级给出分拣分区
// @Tags sorting
// @Produce json
// @Param id path string true "丝锭ID"
// @Success 200 {object} api.Response{data=sorting.Decision}
// @Failure 400 {object} api.Response
// @Failure 404 {object} api.Response
// @Router /v1/bobbins/{id}/sorting-decision [get]
func (h *SortingHandler) BobbinDecision(c *gin.Context) {
	if h.sorting == nil {
		c.JSON(http.StatusServiceUnavailable, api.Error(api.CodeServerError, "本边端未配置自动分拣（EDGE_SORTING_FILE 为空）"))
		return
	}

	b, err := h.bobbin.GetBobbin(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, api.Error(api.CodeNotFound, "丝锭不存在"))
		return
	}

	decision, err := h.sorting.Decide(b.Grade)
	if err != nil {
		c.JSON(http.StatusBadRequest, api.Error(api.CodeParamError, err.Error()))
		return
	}
	c.JSON(http.StatusOK, api.Success(decision))
}
