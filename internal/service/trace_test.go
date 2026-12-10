package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// POY→DTY 追溯只按 source_lot_number 关联，并附双方的质量摘要。
func TestReportService_POYToDTY(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	ctx := context.Background()

	poy, err := client.Lot.Create().
		SetLotNumber("POY-TRACE-1").
		SetProductType(lot.ProductTypePOY).
		SetPlannedQuantity(100).
		SetActualQuantity(90).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dty, err := client.Lot.Create().
		SetLotNumber("DTY-TRACE-1").
		SetProductType(lot.ProductTypeDTY).
		SetSourceLotNumber("POY-TRACE-1").
		SetPlannedQuantity(50).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 引用其它 POY 的 DTY 不得出现在结果里。
	if _, err := client.Lot.Create().
		SetLotNumber("DTY-TRACE-OTHER").
		SetProductType(lot.ProductTypeDTY).
		SetSourceLotNumber("POY-OTHER").
		SetPlannedQuantity(20).
		Save(ctx); err != nil {
		t.Fatal(err)
	}

	score := 90.0
	seedBobbinWithGrade(t, client, poy.ID, "B-POY-1", 1, &score, time.Now())
	seedBobbinWithGrade(t, client, dty.ID, "B-DTY-1", 1, &score, time.Now())
	seedBobbinWithGrade(t, client, dty.ID, "B-DTY-2", 2, &score, time.Now())

	got, err := svc.POYToDTY(ctx, "POY-TRACE-1")
	if err != nil {
		t.Fatalf("POYToDTY: %v", err)
	}
	if got.POY == nil || got.POY.LotNumber != "POY-TRACE-1" || got.POY.BobbinCount != 1 {
		t.Fatalf("POY 摘要异常: %+v", got.POY)
	}
	if got.TotalDTYLots != 1 || len(got.DTY) != 1 {
		t.Fatalf("DTY 数量 = %d, want 1", got.TotalDTYLots)
	}
	if got.DTY[0].LotNumber != "DTY-TRACE-1" || got.DTY[0].BobbinCount != 2 {
		t.Errorf("DTY 摘要异常: %+v", got.DTY[0])
	}
	if got.TotalDTYBobbins != 2 {
		t.Errorf("TotalDTYBobbins = %d, want 2", got.TotalDTYBobbins)
	}
	if len(got.DTY[0].GradeCounts) != 1 || got.DTY[0].GradeCounts[0].Grade != "A" || got.DTY[0].GradeCounts[0].Count != 2 {
		t.Errorf("等级分布异常: %+v", got.DTY[0].GradeCounts)
	}
}

// 空参数、不存在的批次、非 POY 批次都必须给出可行动的 400 级错误。
func TestReportService_POYToDTY_RejectsBadInput(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	ctx := context.Background()

	if _, err := svc.POYToDTY(ctx, "  "); err == nil {
		t.Error("空编号必须报错")
	}
	if _, err := svc.POYToDTY(ctx, "NO-SUCH-LOT"); err == nil {
		t.Error("不存在的批次必须报错")
	}

	if _, err := client.Lot.Create().
		SetLotNumber("DTY-NOT-POY").
		SetProductType(lot.ProductTypeDTY).
		SetPlannedQuantity(1).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := svc.POYToDTY(ctx, "DTY-NOT-POY")
	var svcErr *service.ServiceError
	if !errors.As(err, &svcErr) {
		t.Fatalf("非 POY 批次应返回 ServiceError，得到 %v", err)
	}
}
