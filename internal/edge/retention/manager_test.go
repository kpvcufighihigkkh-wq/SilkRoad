package retention

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbin"
	"github.com/yourusername/igh-silkroad/internal/database/ent/doffing"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/database/ent/pallet"
)

func newTestDB(t *testing.T) (*sql.DB, *ent.Client) {
	t.Helper()
	dsn := fmt.Sprintf("file:retention_%s?mode=memory&cache=shared", t.Name())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB := db
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })

	if _, err := sqlDB.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		t.Fatalf("enable foreign keys: %v", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { client.Close() })
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return sqlDB, client
}

func seedLot(t *testing.T, client *ent.Client) uuid.UUID {
	t.Helper()
	row, err := client.Lot.Create().
		SetLotNumber("RET-LOT-" + uuid.NewString()[:8]).
		SetProductType(lot.ProductTypeFDY).
		SetPlannedQuantity(10).
		Save(context.Background())
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	return row.ID
}

func seedBobbin(t *testing.T, client *ent.Client, lotID uuid.UUID, createdAt time.Time, status bobbin.SyncStatus) *ent.Bobbin {
	t.Helper()
	b := client.Bobbin.Create().
		SetBobbinNumber("RET-B-" + uuid.NewString()[:8]).
		SetLotID(lotID).
		SetSpinningPosition(1).
		SetGrossWeight(5.4).
		SetNetWeight(5.0).
		SetStatus(bobbin.StatusCompleted).
		SetSyncStatus(status).
		SetCreatedAt(createdAt)
	row, err := b.Save(context.Background())
	if err != nil {
		t.Fatalf("seed bobbin: %v", err)
	}
	return row
}

func seedPallet(t *testing.T, client *ent.Client, lotID uuid.UUID, createdAt time.Time) *ent.Pallet {
	t.Helper()
	row, err := client.Pallet.Create().
		SetPalletCode("RET-P-" + uuid.NewString()[:8]).
		SetLotID(lotID).
		SetSyncStatus(pallet.SyncStatusSynced).
		SetCreatedAt(createdAt).
		Save(context.Background())
	if err != nil {
		t.Fatalf("seed pallet: %v", err)
	}
	return row
}

// 只删「已同步且过期」的数据；未同步是边端唯一副本，永不清理；
// 有子记录引用时父记录也必须保留。
func TestManager_PurgeOnce_OnlyOldSyncedAndUnreferenced(t *testing.T) {
	db, client := newTestDB(t)
	ctx := context.Background()
	lotID := seedLot(t, client)
	old := time.Now().AddDate(0, 0, -40)
	young := time.Now().AddDate(0, 0, -1)

	// 独立的老丝锭：应被删除
	seedBobbin(t, client, lotID, old, bobbin.SyncStatusSynced)
	// 未同步的老丝锭：必须保留
	seedBobbin(t, client, lotID, old, bobbin.SyncStatusPending)
	// 年轻丝锭：必须保留
	seedBobbin(t, client, lotID, young, bobbin.SyncStatusSynced)

	// 老托盘 + 年轻丝锭：托盘必须保留（子记录还引用着）
	oldPallet := seedPallet(t, client, lotID, old)
	youngBob := seedBobbin(t, client, lotID, young, bobbin.SyncStatusSynced)
	if _, err := client.Bobbin.UpdateOneID(youngBob.ID).SetPalletID(oldPallet.ID).Save(ctx); err != nil {
		t.Fatalf("attach young bobbin: %v", err)
	}

	// 老托盘 + 老丝锭：先删丝锭，同一轮里托盘也应被删
	oldPallet2 := seedPallet(t, client, lotID, old)
	oldBob := seedBobbin(t, client, lotID, old, bobbin.SyncStatusSynced)
	if _, err := client.Bobbin.UpdateOneID(oldBob.ID).SetPalletID(oldPallet2.ID).Save(ctx); err != nil {
		t.Fatalf("attach old bobbin: %v", err)
	}

	// 老落纱记录：应被删除
	if _, err := client.Doffing.Create().
		SetSpinningLineID(uuid.New()).
		SetSpinningPosition(1).
		SetLotID(lotID).
		SetStatus(doffing.StatusConfirmed).
		SetDoffingTime(old).
		SetSyncStatus(doffing.SyncStatusSynced).
		SetCreatedAt(old).
		Save(ctx); err != nil {
		t.Fatalf("seed doffing: %v", err)
	}

	f := &File{DefaultDays: 30}
	m, err := NewManager(db, f)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	m.vacuum = false

	deleted, err := m.PurgeOnce(ctx)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if deleted["bobbins"] != 2 {
		t.Errorf("bobbins deleted = %d, want 2（仅老且已同步的独立/被删父托盘的锭）", deleted["bobbins"])
	}
	if deleted["pallets"] != 1 {
		t.Errorf("pallets deleted = %d, want 1（只有无子记录的老托盘）", deleted["pallets"])
	}
	if deleted["doffings"] != 1 {
		t.Errorf("doffings deleted = %d, want 1", deleted["doffings"])
	}

	if n, _ := client.Bobbin.Query().Where(bobbin.SyncStatusEQ(bobbin.SyncStatusPending)).Count(ctx); n != 1 {
		t.Errorf("pending bobbins = %d, want 1（未同步数据不得清理）", n)
	}
	if ok, _ := client.Pallet.Query().Where(pallet.IDEQ(oldPallet.ID)).Exist(ctx); !ok {
		t.Error("old pallet with young bobbin was deleted（父记录仍被引用）")
	}
	if ok, _ := client.Pallet.Query().Where(pallet.IDEQ(oldPallet2.ID)).Exist(ctx); ok {
		t.Error("old pallet without children should be deleted")
	}
	if ok, _ := client.Bobbin.Query().Where(bobbin.IDEQ(youngBob.ID)).Exist(ctx); !ok {
		t.Error("young bobbin was deleted")
	}
}

// 0 天 = 永久保留：整类表都不该被清理。
func TestManager_PurgeOnce_ZeroDaysKeepsForever(t *testing.T) {
	db, client := newTestDB(t)
	ctx := context.Background()
	lotID := seedLot(t, client)
	old := time.Now().AddDate(0, 0, -400)
	seedBobbin(t, client, lotID, old, bobbin.SyncStatusSynced)

	f := &File{DefaultDays: 30, Tables: map[string]int{"bobbins": 0}}
	m, err := NewManager(db, f)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	m.vacuum = false

	deleted, err := m.PurgeOnce(ctx)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if deleted["bobbins"] != 0 {
		t.Errorf("bobbins deleted = %d, want 0", deleted["bobbins"])
	}
	if n, _ := client.Bobbin.Query().Count(ctx); n != 1 {
		t.Errorf("bobbins = %d, want 1", n)
	}
}
