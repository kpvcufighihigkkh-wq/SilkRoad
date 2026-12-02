package v1

import (
	"encoding/csv"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 报表导出的核心契约：同一份聚合结果写出可被 Excel 直接打开的表，
// 可空列写成空串而不是 <nil>，中文表头带 BOM 不乱码。
func TestWriteQualityCSV_Contents(t *testing.T) {
	score := 3.25
	resp := &service.QualityDistributionResponse{
		Range: service.ReportRange{Start: "2026-12-01T00:00:00Z", End: "2026-12-02T00:00:00Z"},
		Qualified: service.QualifiedStats{
			QualifiedCount: 8, UnqualifiedCount: 2, UnspecifiedCount: 1,
			TotalCount: 11, QualifiedRate: 0.8,
		},
		ByGrade:      []service.GradeCount{{Grade: "AA", Count: 8}, {Grade: "A", Count: 2}},
		TopDefects:   []service.DefectCount{{DefectReason: "毛丝", Count: 2}},
		AverageScore: &score,
		ScoredCount:  9,
		ByDimension:  []service.DimensionStat{{Dimension: "vision", PassCount: 7, FailCount: 1, NACount: 1, QualifiedRate: 0.875}},
	}

	var buf strings.Builder
	w := csv.NewWriter(&buf)
	if err := writeQualityCSV(w, resp); err != nil {
		t.Fatalf("writeQualityCSV: %v", err)
	}
	w.Flush()

	out := buf.String()
	for _, want := range []string{
		"区间起点,2026-12-01T00:00:00Z",
		"合格率,0.8",
		"平均分,3.25",
		"AA,8",
		"毛丝,2",
		"vision,7,1,1,0.875",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("CSV 缺少 %q：\n%s", want, out)
		}
	}
}

func TestWriteQualityCSV_NullAverageScore(t *testing.T) {
	resp := &service.QualityDistributionResponse{}
	var buf strings.Builder
	w := csv.NewWriter(&buf)
	if err := writeQualityCSV(w, resp); err != nil {
		t.Fatalf("writeQualityCSV: %v", err)
	}
	w.Flush()
	if !strings.Contains(buf.String(), "平均分,\n") {
		t.Errorf("空平均分应写成空串，实际：\n%s", buf.String())
	}
}

func TestWriteMachineOperatorCSV_NullableIDs(t *testing.T) {
	name := "一号线"
	resp := &service.MachineOperatorResponse{
		Range: service.ReportRange{Start: "s", End: "e"},
		BySpinningLine: []service.SpinningLineStat{
			{SpinningLineID: "id-1", SpinningLineName: &name, DoffingCount: 3, ActualWeight: 12.5},
			{SpinningLineID: "id-2", SpinningLineName: nil, DoffingCount: 1, ActualWeight: 4},
		},
		ByOperator:  []service.OperatorStat{{OperatorID: nil, DoffingCount: 4}},
		ByInspector: []service.InspectorStat{{InspectorID: nil, InspectionCount: 2}},
	}
	var buf strings.Builder
	w := csv.NewWriter(&buf)
	if err := writeMachineOperatorCSV(w, resp); err != nil {
		t.Fatalf("writeMachineOperatorCSV: %v", err)
	}
	w.Flush()
	out := buf.String()
	for _, want := range []string{"id-1,一号线,3,12.5", "id-2,,1,4", "操作员ID,落纱数\n,4", "检测员ID,检测数\n,2"} {
		if !strings.Contains(out, want) {
			t.Errorf("CSV 缺少 %q：\n%s", want, out)
		}
	}
}

func TestWriteProductionOverviewCSV_Contents(t *testing.T) {
	resp := &service.ProductionOverviewResponse{
		Range: service.ReportRange{Start: "s", End: "e"},
		Totals: service.ProductionTotals{
			LotCount: 2, PlannedQuantity: 100, ActualQuantity: 90, CompletionRate: 0.9,
		},
		ByStatus:  []service.LotStatusStat{{Status: "running", LotCount: 1, PlannedQuantity: 50, ActualQuantity: 40}},
		ByProduct: []service.ProductTypeStat{{ProductType: "FDY", LotCount: 2, PlannedQuantity: 100, ActualQuantity: 90}},
		ByEdge:    []service.EdgeLotStat{{EdgeID: nil, LotCount: 2, PlannedQuantity: 100, ActualQuantity: 90}},
	}
	var buf strings.Builder
	w := csv.NewWriter(&buf)
	if err := writeProductionOverviewCSV(w, resp); err != nil {
		t.Fatalf("writeProductionOverviewCSV: %v", err)
	}
	w.Flush()
	out := buf.String()
	for _, want := range []string{"合计,2,100,90,0.9", "running,1,50,40", "FDY,2,100,90", "来源设备,批次数,计划量,实际量\n,2,100,90"} {
		if !strings.Contains(out, want) {
			t.Errorf("CSV 缺少 %q：\n%s", want, out)
		}
	}
}

// format=csv 识别不区分大小写，其他值仍走 JSON。
func TestWantsCSV(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := map[string]bool{"csv": true, "CSV": true, " csv ": true, "": false, "json": false}
	for format, want := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/?format="+url.QueryEscape(format), nil)
		if got := wantsCSV(c); got != want {
			t.Errorf("wantsCSV(format=%q) = %v, want %v", format, got, want)
		}
	}
}

// 附件响应带 UTF-8 BOM 与正确的 Content-Disposition，浏览器才会下载成文件。
func TestRespondCSV_HeadersAndBOM(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/", nil)

	respondCSV(c, "demo", func(cw *csv.Writer) error {
		return cw.Write([]string{"列", "值"})
	})

	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("Content-Type = %q", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "demo-") || !strings.HasSuffix(cd, ".csv\"") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if !strings.HasPrefix(w.Body.String(), "\xEF\xBB\xBF") {
		t.Error("CSV 缺少 UTF-8 BOM")
	}
}
