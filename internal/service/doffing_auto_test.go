package service_test

import (
	"context"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/database/ent/doffing"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 自动落纱按业务编码解析线体、按 latest in_progress 解析批次，
// 生成的落纱必须是 pending，且与手工建单同一套状态语义。
func TestDoffingService_TriggerAutomaticDoffing(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewDoffingService(client)
	ctx := context.Background()

	line, err := client.SpinningLine.Create().
		SetLineName("A线").
		SetLineNumber("LINE-AUTO").
		Save(ctx)
	if err != nil {
		t.Fatalf("seed line: %v", err)
	}
	lotID := seedLot(t, client, "AUTO-LOT-1")

	got, err := svc.TriggerAutomaticDoffing(ctx, "LINE-AUTO", "", 3)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if got.SpinningLineID != line.ID.String() || got.SpinningPosition != 3 || got.LotID != lotID.String() {
		t.Fatalf("unexpected doffing: %+v", got)
	}
	if got.Status != string(doffing.StatusPending) {
		t.Errorf("Status = %q, want pending（自动落纱只建单，等确认）", got.Status)
	}
}

// 显式 lot_number 优先于「最新 in_progress 批次」。
func TestDoffingService_TriggerAutomaticDoffing_UsesExplicitLot(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewDoffingService(client)
	ctx := context.Background()

	if _, err := client.SpinningLine.Create().
		SetLineName("B线").SetLineNumber("LINE-B").Save(ctx); err != nil {
		t.Fatalf("seed line: %v", err)
	}
	seedLot(t, client, "AUTO-LOT-OLD")
	want := seedLot(t, client, "AUTO-LOT-EXPLICIT")

	got, err := svc.TriggerAutomaticDoffing(ctx, "LINE-B", "AUTO-LOT-EXPLICIT", 1)
	if err != nil {
		t.Fatalf("trigger: %v", err)
	}
	if got.LotID != want.String() {
		t.Fatalf("LotID = %s, want explicit %s", got.LotID, want)
	}
}

// 线体不存在、无在产批次、锁定批次都必须给出业务错误，而不是建一条脏记录。
func TestDoffingService_TriggerAutomaticDoffing_Errors(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewDoffingService(client)
	ctx := context.Background()

	if _, err := svc.TriggerAutomaticDoffing(ctx, "", "", 1); err == nil {
		t.Fatal("empty line should be rejected")
	}
	if _, err := svc.TriggerAutomaticDoffing(ctx, "LINE-NOPE", "", 1); err == nil {
		t.Fatal("unknown line should be rejected")
	}

	if _, err := client.SpinningLine.Create().
		SetLineName("C线").SetLineNumber("LINE-C").Save(ctx); err != nil {
		t.Fatalf("seed line: %v", err)
	}
	// 没有任何 in_progress 批次
	if _, err := svc.TriggerAutomaticDoffing(ctx, "LINE-C", "", 1); err == nil {
		t.Fatal("no in_progress lot should be rejected")
	}

	lotID := seedLot(t, client, "AUTO-LOT-LOCKED")
	lotSvc := service.NewLotService(client)
	if _, err := lotSvc.SetLocked(ctx, lotID.String(), true); err != nil {
		t.Fatalf("lock: %v", err)
	}
	if _, err := svc.TriggerAutomaticDoffing(ctx, "LINE-C", "AUTO-LOT-LOCKED", 1); err == nil {
		t.Fatal("locked lot should be rejected")
	}

	var n int
	n, _ = client.Doffing.Query().Count(ctx)
	if n != 0 {
		t.Fatalf("失败的触发不应留下落纱记录，got %d", n)
	}
}
