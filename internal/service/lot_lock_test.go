package service_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 锁定状态必须能读回：页面靠 is_locked 判断是否允许继续操作。
func TestLotService_SetLocked_ToGGLE(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewLotService(client)
	ctx := context.Background()
	lotID := seedLot(t, client, "LOCK-LOT-001")

	got, err := svc.SetLocked(ctx, lotID.String(), true)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	if !got.IsLocked {
		t.Fatal("IsLocked = false, want true")
	}

	got, err = svc.SetLocked(ctx, lotID.String(), false)
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if got.IsLocked {
		t.Fatal("IsLocked = true, want false")
	}
}

func TestLotService_SetLocked_Errors(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewLotService(client)

	if _, err := svc.SetLocked(context.Background(), "not-a-uuid", true); err == nil {
		t.Fatal("invalid id should be rejected")
	}
	_, err := svc.SetLocked(context.Background(), uuid.NewString(), true)
	if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 40001 {
		t.Fatalf("missing lot: want ServiceError(40001), got %#v", err)
	}
}

// 锁定后新增落纱必须被拒绝；解锁后恢复，且错误码是业务冲突而不是 500。
func TestDoffingService_LockedLotRejectsCreateDoffing(t *testing.T) {
	client := newTestClient(t)
	lotSvc := service.NewLotService(client)
	doffSvc := service.NewDoffingService(client)
	ctx := context.Background()
	lotID := seedLot(t, client, "LOCK-LOT-002")

	if _, err := lotSvc.SetLocked(ctx, lotID.String(), true); err != nil {
		t.Fatalf("lock: %v", err)
	}

	req := &service.CreateDoffingRequest{
		SpinningLineID:   uuid.NewString(),
		SpinningPosition: 1,
		LotID:            lotID.String(),
	}
	_, err := doffSvc.CreateDoffing(ctx, req)
	if err == nil {
		t.Fatal("locked lot should reject new doffing")
	}
	if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 30001 {
		t.Fatalf("want ServiceError(30001), got %#v", err)
	}

	if _, err := lotSvc.SetLocked(ctx, lotID.String(), false); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if _, err := doffSvc.CreateDoffing(ctx, req); err != nil {
		t.Fatalf("unlocked lot should accept doffing: %v", err)
	}
}

// 锁定后码垛必须被拒绝，不能悄悄把一个已封批的托盘继续加锭。
func TestPalletService_PackBobbins_RejectsLockedLot(t *testing.T) {
	client := newTestClient(t)
	lotSvc := service.NewLotService(client)
	palletSvc := service.NewPalletService(client)
	ctx := context.Background()
	lotID := seedLot(t, client, "LOCK-LOT-003")
	bobbins := seedPackableBobbins(t, client, lotID, 2)

	p, err := palletSvc.CreatePallet(ctx, &service.CreatePalletRequest{LotID: lotID.String()})
	if err != nil {
		t.Fatalf("CreatePallet: %v", err)
	}
	if _, err := lotSvc.SetLocked(ctx, lotID.String(), true); err != nil {
		t.Fatalf("lock: %v", err)
	}

	_, err = palletSvc.PackBobbins(ctx, p.ID, &service.PackBobbinsRequest{BobbinIDs: bobbins})
	if err == nil {
		t.Fatal("locked lot should reject packing")
	}
	if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 30001 {
		t.Fatalf("want ServiceError(30001), got %#v", err)
	}
}

// DTY 批次锁定后连纸箱都不许建（装箱归属批次）。
func TestCartonService_RejectsLockedLot(t *testing.T) {
	client := newTestClient(t)
	lotSvc := service.NewLotService(client)
	cartonSvc := service.NewCartonService(client)
	ctx := context.Background()
	lotID := seedDTYLot(t, client, "LOCK-LOT-DTY")

	if _, err := lotSvc.SetLocked(ctx, lotID.String(), true); err != nil {
		t.Fatalf("lock: %v", err)
	}

	_, err := cartonSvc.CreateCarton(ctx, &service.CreateCartonRequest{LotID: lotID.String()})
	if err == nil {
		t.Fatal("locked lot should reject carton creation")
	}
	if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 30001 {
		t.Fatalf("want ServiceError(30001), got %#v", err)
	}
}
