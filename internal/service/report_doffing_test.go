package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/doffing"
	"github.com/yourusername/igh-silkroad/internal/service"
)

func seedDoffingAt(t *testing.T, client *ent.Client, lotID, lineID uuid.UUID, operator *uuid.UUID, at time.Time, status doffing.Status, weight float64) {
	t.Helper()
	b := client.Doffing.Create().
		SetSpinningLineID(lineID).
		SetSpinningPosition(1).
		SetLotID(lotID).
		SetStatus(status).
		SetDoffingTime(at).
		SetActualWeight(weight)
	if operator != nil {
		b.SetOperatorID(*operator)
	}
	if _, err := b.Save(context.Background()); err != nil {
		t.Fatalf("seed doffing: %v", err)
	}
}

// 日维度按本地日期聚合；作废落纱不计入产量。
func TestDoffingStats_GroupByDay_ExcludesCancelled(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	ctx := context.Background()

	lotID := seedLot(t, client, "STAT-LOT-001")
	lineA, lineB := uuid.New(), uuid.New()
	d1 := time.Date(2026, 1, 1, 9, 0, 0, 0, time.Local)
	d2 := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)

	seedDoffingAt(t, client, lotID, lineA, nil, d1, doffing.StatusConfirmed, 5.0)
	seedDoffingAt(t, client, lotID, lineB, nil, d1.Add(time.Hour), doffing.StatusPending, 5.0)
	seedDoffingAt(t, client, lotID, lineA, nil, d1.Add(2*time.Hour), doffing.StatusCancelled, 5.0) // 不计入
	seedDoffingAt(t, client, lotID, lineA, nil, d2, doffing.StatusConfirmed, 4.0)

	got, err := svc.DoffingStats(ctx, d1.Add(-time.Hour), d2.Add(time.Hour), service.DoffingGroupByDay)
	if err != nil {
		t.Fatalf("DoffingStats: %v", err)
	}
	if len(got.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(got.Rows))
	}
	if got.Rows[0].Key != "2026-01-01" || got.Rows[0].DoffingCount != 2 || got.Rows[0].ActualWeight != 10.0 {
		t.Errorf("day1 = %+v, want key=2026-01-01 count=2 weight=10", got.Rows[0])
	}
	if got.Rows[1].Key != "2026-01-02" || got.Rows[1].DoffingCount != 1 {
		t.Errorf("day2 = %+v", got.Rows[1])
	}
}

// 产线与操作员维度：未记录操作员的落纱归入空 key，不能被丢掉。
func TestDoffingStats_GroupByLineAndOperator(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	ctx := context.Background()

	lotID := seedLot(t, client, "STAT-LOT-002")
	lineA, lineB := uuid.New(), uuid.New()
	op := uuid.New()
	at := time.Date(2026, 2, 1, 9, 0, 0, 0, time.Local)

	seedDoffingAt(t, client, lotID, lineA, &op, at, doffing.StatusConfirmed, 5.0)
	seedDoffingAt(t, client, lotID, lineA, &op, at.Add(time.Minute), doffing.StatusConfirmed, 5.0)
	seedDoffingAt(t, client, lotID, lineB, nil, at.Add(2*time.Minute), doffing.StatusConfirmed, 5.0)

	byLine, err := svc.DoffingStats(ctx, at.Add(-time.Hour), at.Add(time.Hour), service.DoffingGroupByLine)
	if err != nil {
		t.Fatalf("by line: %v", err)
	}
	if len(byLine.Rows) != 2 {
		t.Fatalf("line rows = %d, want 2", len(byLine.Rows))
	}
	if byLine.Rows[0].Key != lineA.String() || byLine.Rows[0].DoffingCount != 2 {
		t.Errorf("first line row = %+v", byLine.Rows[0])
	}

	byOp, err := svc.DoffingStats(ctx, at.Add(-time.Hour), at.Add(time.Hour), service.DoffingGroupByOperator)
	if err != nil {
		t.Fatalf("by operator: %v", err)
	}
	if len(byOp.Rows) != 2 {
		t.Fatalf("operator rows = %d, want 2", len(byOp.Rows))
	}
	var empty int
	for _, r := range byOp.Rows {
		if r.Key == "" {
			empty = r.DoffingCount
		}
	}
	if empty != 1 {
		t.Errorf("unassigned operator count = %d, want 1", empty)
	}
}

func TestDoffingStats_RejectsUnknownGroupBy(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewReportService(client)
	_, err := svc.DoffingStats(context.Background(), time.Now().Add(-time.Hour), time.Now(), "week")
	if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 10001 {
		t.Fatalf("want ServiceError(10001), got %#v", err)
	}
}
