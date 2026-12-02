package v1

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/api"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 报表 CSV 导出。
//
// 内置报表原本只有 JSON 视图，现场要把数据交给 Excel/BI 时只能手工抄。
// 导出复用同一份聚合结果：format=csv 时改写出 CSV，不再查一次库，
// 避免"页面看到的数"和"导出的数"来自两个时间点。

// wantsCSV 判断本次请求是否要求 CSV。
func wantsCSV(c *gin.Context) bool {
	return strings.EqualFold(strings.TrimSpace(c.Query("format")), "csv")
}

// respondCSV 把写好的 CSV 作为附件返回。
func respondCSV(c *gin.Context, kind string, write func(*csv.Writer) error) {
	var buf bytes.Buffer
	// BOM：缺了它 Excel 会把中文表头按 GBK 打开成乱码。
	buf.WriteString("\xEF\xBB\xBF")

	w := csv.NewWriter(&buf)
	if err := write(w); err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}
	w.Flush()
	if err := w.Error(); err != nil {
		c.JSON(http.StatusInternalServerError, api.Error(api.CodeServerError, err.Error()))
		return
	}

	filename := fmt.Sprintf("%s-%s.csv", kind, time.Now().Format("20060102"))
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	c.String(http.StatusOK, buf.String())
}

// optString 把可空字段写成空串而不是 "<nil>"。
func optString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func optFloat(p *float64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

// fnum 用最短可解析表示写浮点：报表数值不进 Excel 公式，不需要千分位。
func fnum(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func writeCSVRange(w *csv.Writer, r service.ReportRange) error {
	return w.Write([]string{"区间起点", r.Start, "区间终点", r.End})
}

func writeQualityCSV(w *csv.Writer, resp *service.QualityDistributionResponse) error {
	if err := writeCSVRange(w, resp.Range); err != nil {
		return err
	}
	w.Write([]string{})
	w.Write([]string{"指标", "值"})
	w.Write([]string{"合格数", strconv.Itoa(resp.Qualified.QualifiedCount)})
	w.Write([]string{"不合格数", strconv.Itoa(resp.Qualified.UnqualifiedCount)})
	w.Write([]string{"未判定数", strconv.Itoa(resp.Qualified.UnspecifiedCount)})
	w.Write([]string{"总数", strconv.Itoa(resp.Qualified.TotalCount)})
	w.Write([]string{"合格率", fnum(resp.Qualified.QualifiedRate)})
	w.Write([]string{"平均分", optFloat(resp.AverageScore)})
	w.Write([]string{"已评分数量", strconv.Itoa(resp.ScoredCount)})

	w.Write([]string{})
	w.Write([]string{"等级", "数量"})
	for _, g := range resp.ByGrade {
		if err := w.Write([]string{g.Grade, strconv.Itoa(g.Count)}); err != nil {
			return err
		}
	}

	w.Write([]string{})
	w.Write([]string{"缺陷原因", "数量"})
	for _, d := range resp.TopDefects {
		if err := w.Write([]string{d.DefectReason, strconv.Itoa(d.Count)}); err != nil {
			return err
		}
	}

	w.Write([]string{})
	w.Write([]string{"质检项", "通过", "不通过", "不适用", "合格率"})
	for _, d := range resp.ByDimension {
		if err := w.Write([]string{
			d.Dimension,
			strconv.Itoa(d.PassCount),
			strconv.Itoa(d.FailCount),
			strconv.Itoa(d.NACount),
			fnum(d.QualifiedRate),
		}); err != nil {
			return err
		}
	}
	return nil
}

func writeMachineOperatorCSV(w *csv.Writer, resp *service.MachineOperatorResponse) error {
	if err := writeCSVRange(w, resp.Range); err != nil {
		return err
	}

	w.Write([]string{})
	w.Write([]string{"机台ID", "机台名称", "落纱数", "实际重量"})
	for _, s := range resp.BySpinningLine {
		if err := w.Write([]string{
			s.SpinningLineID,
			optString(s.SpinningLineName),
			strconv.Itoa(s.DoffingCount),
			fnum(s.ActualWeight),
		}); err != nil {
			return err
		}
	}

	w.Write([]string{})
	w.Write([]string{"操作员ID", "落纱数"})
	for _, s := range resp.ByOperator {
		if err := w.Write([]string{optString(s.OperatorID), strconv.Itoa(s.DoffingCount)}); err != nil {
			return err
		}
	}

	w.Write([]string{})
	w.Write([]string{"检测员ID", "检测数"})
	for _, s := range resp.ByInspector {
		if err := w.Write([]string{optString(s.InspectorID), strconv.Itoa(s.InspectionCount)}); err != nil {
			return err
		}
	}
	return nil
}

func writeProductionOverviewCSV(w *csv.Writer, resp *service.ProductionOverviewResponse) error {
	if err := writeCSVRange(w, resp.Range); err != nil {
		return err
	}

	w.Write([]string{})
	w.Write([]string{"总计", "批次数", "计划量", "实际量", "完成率"})
	w.Write([]string{
		"合计",
		strconv.Itoa(resp.Totals.LotCount),
		strconv.Itoa(resp.Totals.PlannedQuantity),
		strconv.Itoa(resp.Totals.ActualQuantity),
		fnum(resp.Totals.CompletionRate),
	})

	w.Write([]string{})
	w.Write([]string{"状态", "批次数", "计划量", "实际量"})
	for _, s := range resp.ByStatus {
		if err := w.Write([]string{
			s.Status,
			strconv.Itoa(s.LotCount),
			strconv.Itoa(s.PlannedQuantity),
			strconv.Itoa(s.ActualQuantity),
		}); err != nil {
			return err
		}
	}

	w.Write([]string{})
	w.Write([]string{"产品类型", "批次数", "计划量", "实际量"})
	for _, s := range resp.ByProduct {
		if err := w.Write([]string{
			s.ProductType,
			strconv.Itoa(s.LotCount),
			strconv.Itoa(s.PlannedQuantity),
			strconv.Itoa(s.ActualQuantity),
		}); err != nil {
			return err
		}
	}

	w.Write([]string{})
	w.Write([]string{"来源设备", "批次数", "计划量", "实际量"})
	for _, s := range resp.ByEdge {
		if err := w.Write([]string{
			optString(s.EdgeID),
			strconv.Itoa(s.LotCount),
			strconv.Itoa(s.PlannedQuantity),
			strconv.Itoa(s.ActualQuantity),
		}); err != nil {
			return err
		}
	}
	return nil
}
