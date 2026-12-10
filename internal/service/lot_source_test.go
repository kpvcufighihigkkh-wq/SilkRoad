package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/service"
)

// source_lot_number 只允许 DTY 批次填写：其它类型填写属于录入错误。
func TestLotService_CreateLot_SourceLotNumber(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewLotService(client)
	ctx := context.Background()

	dty, err := svc.CreateLot(ctx, &service.CreateLotRequest{
		LotNumber:       "DTY-SRC-1",
		ProductType:     "DTY",
		PlannedQuantity: 10,
		SourceLotNumber: "POY-SRC-1",
	})
	if err != nil {
		t.Fatalf("DTY 批次应允许填写上游 POY: %v", err)
	}
	if dty.SourceLotNumber != "POY-SRC-1" {
		t.Errorf("SourceLotNumber = %q, want POY-SRC-1", dty.SourceLotNumber)
	}

	_, err = svc.CreateLot(ctx, &service.CreateLotRequest{
		LotNumber:       "POY-SRC-BAD",
		ProductType:     "POY",
		PlannedQuantity: 10,
		SourceLotNumber: "POY-SRC-1",
	})
	var svcErr *service.ServiceError
	if err == nil {
		t.Fatal("非 DTY 批次填写 source_lot_number 必须被拒绝")
	}
	if !errors.As(err, &svcErr) || svcErr.Code != 10001 {
		t.Fatalf("错误码异常: %v", err)
	}
}
