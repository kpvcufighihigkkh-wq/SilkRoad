package service_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// seedBobbinWithGrade 造一个丝锭及其质检记录；score 为 nil 表示未评分。
func seedBobbinWithGrade(t *testing.T, client *ent.Client, lotID uuid.UUID, number string, position int, score *float64, inspectedAt time.Time) *ent.Bobbin {
	t.Helper()
	ctx := context.Background()

	b, err := client.Bobbin.Create().
		SetBobbinNumber(number).
		SetLotID(lotID).
		SetSpinningPosition(position).
		SetGrossWeight(1.2).
		SetNetWeight(1.0).
		Save(ctx)
	if err != nil {
		t.Fatalf("创建丝锭失败: %v", err)
	}

	create := client.BobbinGrade.Create().
		SetBobbinID(b.ID).
		SetGrade("A").
		SetInspectedAt(inspectedAt)
	if score != nil {
		create.SetFinalScore(*score)
	}
	if _, err := create.Save(ctx); err != nil {
		t.Fatalf("创建质检记录失败: %v", err)
	}
	return b
}

func seedLotForSPC(t *testing.T, client *ent.Client, number string) *ent.Lot {
	t.Helper()
	l, err := client.Lot.Create().
		SetLotNumber(number).
		SetProductType(lot.ProductTypePOY).
		SetPlannedQuantity(100).
		Save(context.Background())
	if err != nil {
		t.Fatalf("创建批次失败: %v", err)
	}
	return l
}

// 统计量按样本标准差计算，越限点必须标出；未评分记录不进入样本。
func TestReportService_SPC_ControlLimitsAndViolation(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	inside := start.Add(48 * time.Hour)

	l := seedLotForSPC(t, client, "POY-SPC-001")
	base := 10.0
	for i := 0; i < 20; i++ {
		seedBobbinWithGrade(t, client, l.ID, "B-SPC-"+string(rune('A'+i)), i+1, &base, inside.Add(time.Duration(i)*time.Minute))
	}
	outlier := 100.0
	outlierBobbin := seedBobbinWithGrade(t, client, l.ID, "B-SPC-OUT", 21, &outlier, inside.Add(time.Hour))
	// 未评分记录：必须被排除，不能按 0 分参与统计。
	seedBobbinWithGrade(t, client, l.ID, "B-SPC-NOSCORE", 22, nil, inside.Add(2*time.Hour))

	got, err := svc.SPC(context.Background(), start, end, nil)
	if err != nil {
		t.Fatalf("SPC: %v", err)
	}
	if got.SampleSize != 21 {
		t.Fatalf("SampleSize = %d, want 21（排除未评分记录）", got.SampleSize)
	}
	if math.Abs(got.Mean-14.286) > 0.01 {
		t.Errorf("Mean = %v, want ≈14.286", got.Mean)
	}
	if math.Abs(got.StdDev-19.64) > 0.05 {
		t.Errorf("StdDev = %v, want ≈19.64（样本标准差）", got.StdDev)
	}
	// 控制限（14.29 ± 3×19.64）必须把 100 分判为越上限。
	if got.UCL >= 100 || got.LCL >= 0 {
		t.Errorf("UCL/LCL 异常: %v / %v", got.UCL, got.LCL)
	}
	if got.OutOfControl != 1 {
		t.Errorf("OutOfControl = %d, want 1", got.OutOfControl)
	}

	var found bool
	for _, p := range got.Points {
		if p.BobbinNumber == outlierBobbin.BobbinNumber {
			found = true
			if p.Violation != "above_ucl" {
				t.Errorf("离群点 Violation = %q, want above_ucl", p.Violation)
			}
			if p.LotNumber != "POY-SPC-001" || p.SpinningPosition != 21 {
				t.Errorf("点位元数据缺失: %+v", p)
			}
		}
	}
	if !found {
		t.Fatal("未找到离群点")
	}
}

// 按批次过滤后，统计与点位都只包含该批次。
func TestReportService_SPC_FiltersByLot(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	inside := start.Add(24 * time.Hour)

	a := seedLotForSPC(t, client, "LOT-A")
	b := seedLotForSPC(t, client, "LOT-B")
	v := 88.0
	seedBobbinWithGrade(t, client, a.ID, "B-A-1", 1, &v, inside)
	seedBobbinWithGrade(t, client, b.ID, "B-B-1", 1, &v, inside)

	got, err := svc.SPC(context.Background(), start, end, &a.ID)
	if err != nil {
		t.Fatalf("SPC: %v", err)
	}
	if got.SampleSize != 1 || len(got.Points) != 1 {
		t.Fatalf("样本数 = %d / 点位数 = %d, want 1/1", got.SampleSize, len(got.Points))
	}
	if got.Points[0].LotNumber != "LOT-A" {
		t.Errorf("点位批次 = %q, want LOT-A", got.Points[0].LotNumber)
	}
	// 单样本时 σ 无意义，控制限收敛到均值且不判越限。
	if got.StdDev != 0 || got.UCL != got.Mean || got.LCL != got.Mean || got.OutOfControl != 0 {
		t.Errorf("单样本控制限异常: %+v", got)
	}
}

func TestReportService_SPC_EmptyRange(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)

	got, err := svc.SPC(context.Background(), start, end, nil)
	if err != nil {
		t.Fatalf("SPC: %v", err)
	}
	if got.SampleSize != 0 || len(got.Points) != 0 || got.Mean != 0 || got.OutOfControl != 0 {
		t.Fatalf("空区间响应异常: %+v", got)
	}
}
