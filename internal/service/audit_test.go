package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/auditlog"
	"github.com/yourusername/igh-silkroad/internal/service"
)

func newAuditFixture(t *testing.T) (*service.AuditService, *ent.Client) {
	t.Helper()
	client := newTestClient(t)
	return service.NewAuditService(client), client
}

// newAuditEntry 构造一条字段齐全的写入条目（id 由调用方决定是否补 actor_id）。
func newAuditEntry(action, result string) *service.AuditEntry {
	return &service.AuditEntry{
		ActorUsername: "alice",
		ActorRole:     "admin",
		Action:        action,
		ResourceType:  "user",
		ResourceID:    "u-1",
		Method:        "POST",
		Route:         "/v1/users",
		StatusCode:    200,
		Result:        result,
		IP:            "127.0.0.1",
		UserAgent:     "go-test",
	}
}

func TestAuditService_RecordPersistsAllFields(t *testing.T) {
	svc, client := newAuditFixture(t)
	ctx := context.Background()

	actor := uuid.New()
	e := newAuditEntry("user.create", "success")
	e.ActorID = &actor
	e.Detail = map[string]any{"reason": "ok"}

	before := time.Now().Add(-time.Second)
	got, err := svc.Record(ctx, e)
	if err != nil {
		t.Fatalf("Record failed: %v", err)
	}
	if got.OccurredAt.Before(before) {
		t.Errorf("occurred_at = %v，早于写入时刻 %v", got.OccurredAt, before)
	}
	if got.ActorID == nil || *got.ActorID != actor.String() {
		t.Errorf("actor_id = %v, want %s", got.ActorID, actor)
	}
	if got.Action != "user.create" || got.Result != "success" || got.StatusCode != 200 {
		t.Errorf("动作/结果/状态码不符: %+v", got)
	}
	if got.Detail["reason"] != "ok" {
		t.Errorf("detail 丢失: %v", got.Detail)
	}

	// 必须真的落库，而不是只回显内存对象
	row, err := client.AuditLog.Query().Where(auditlog.ActionEQ("user.create")).Only(ctx)
	if err != nil {
		t.Fatalf("查库失败: %v", err)
	}
	if row.ActorUsername != "alice" || row.Route != "/v1/users" || row.Method != "POST" {
		t.Errorf("落库字段不符: %+v", row)
	}
}

// 登录失败没有可信身份：actor_id 必须允许为空，且 detail 能存原因码。
func TestAuditService_RecordAllowsAnonymous(t *testing.T) {
	svc, client := newAuditFixture(t)
	ctx := context.Background()

	e := newAuditEntry("user.login", "failed")
	e.ActorID = nil
	e.StatusCode = 401
	e.Detail = map[string]any{"reason": "bad_credentials"}

	got, err := svc.Record(ctx, e)
	if err != nil {
		t.Fatalf("匿名审计写入失败: %v", err)
	}
	if got.ActorID != nil {
		t.Errorf("actor_id = %v, want nil", *got.ActorID)
	}

	row, err := client.AuditLog.Query().Only(ctx)
	if err != nil {
		t.Fatalf("查库失败: %v", err)
	}
	if row.ActorID != uuid.Nil {
		t.Errorf("落库 actor_id = %v, want 空", row.ActorID)
	}
	// ent 的 Optional 字段在实体上是零值，NULL 语义要用谓词确认
	nulls, err := client.AuditLog.Query().Where(auditlog.ActorIDIsNil()).Count(ctx)
	if err != nil {
		t.Fatalf("查库失败: %v", err)
	}
	if nulls != 1 {
		t.Errorf("actor_id IS NULL 的行数 = %d, want 1", nulls)
	}
}

func TestAuditService_RecordRejectsInvalidResult(t *testing.T) {
	svc, _ := newAuditFixture(t)

	e := newAuditEntry("user.create", "maybe")
	_, err := svc.Record(context.Background(), e)
	assertServiceCode(t, err, 10001)
}

func TestAuditService_ListFiltersAndOrders(t *testing.T) {
	svc, client := newAuditFixture(t)
	ctx := context.Background()

	actorA := uuid.New()
	entries := []*service.AuditEntry{
		{Action: "user.create", ResourceType: "user", Result: "success", ActorID: &actorA, StatusCode: 200, Method: "POST", Route: "/v1/users", ActorUsername: "alice"},
		{Action: "user.update", ResourceType: "user", Result: "failed", StatusCode: 403, Method: "PUT", Route: "/v1/users/:id", ActorUsername: "bob"},
		{Action: "edge.create", ResourceType: "edge", Result: "success", StatusCode: 200, Method: "POST", Route: "/v1/edges", ActorUsername: "alice"},
	}
	for _, e := range entries {
		e.IP = "127.0.0.1"
		if _, err := svc.Record(ctx, e); err != nil {
			t.Fatalf("seed audit failed: %v", err)
		}
	}

	t.Run("按动作过滤", func(t *testing.T) {
		rows, total, err := svc.List(ctx, service.AuditFilter{Action: "user.create"}, 1, 20)
		if err != nil {
			t.Fatalf("List failed: %v", err)
		}
		if total != 1 || len(rows) != 1 || rows[0].Action != "user.create" {
			t.Fatalf("total=%d rows=%d, want 1 条 user.create", total, len(rows))
		}
	})

	t.Run("按操作者与结果过滤", func(t *testing.T) {
		rows, total, err := svc.List(ctx, service.AuditFilter{ActorID: actorA.String(), Result: "success"}, 1, 20)
		if err != nil {
			t.Fatalf("List failed: %v", err)
		}
		if total != 1 || len(rows) != 1 || rows[0].Action != "user.create" {
			t.Fatalf("actor+result 过滤结果不符: total=%d rows=%+v", total, rows)
		}
	})

	t.Run("按时间范围过滤", func(t *testing.T) {
		since := time.Now().Add(-time.Minute)
		until := time.Now().Add(time.Minute)
		_, total, err := svc.List(ctx, service.AuditFilter{From: &since, To: &until}, 1, 20)
		if err != nil {
			t.Fatalf("List failed: %v", err)
		}
		if total != 3 {
			t.Fatalf("时间范围内 total = %d, want 3", total)
		}

		future := time.Now().Add(time.Hour)
		_, total, err = svc.List(ctx, service.AuditFilter{From: &future}, 1, 20)
		if err != nil {
			t.Fatalf("List failed: %v", err)
		}
		if total != 0 {
			t.Fatalf("未来起点 total = %d, want 0", total)
		}
	})

	t.Run("分页", func(t *testing.T) {
		rows, total, err := svc.List(ctx, service.AuditFilter{}, 2, 2)
		if err != nil {
			t.Fatalf("List failed: %v", err)
		}
		if total != 3 || len(rows) != 1 {
			t.Fatalf("第 2 页 total=%d len=%d, want 3/1", total, len(rows))
		}
	})

	t.Run("非法 actor_id 拒绝", func(t *testing.T) {
		_, _, err := svc.List(ctx, service.AuditFilter{ActorID: "not-a-uuid"}, 1, 20)
		assertServiceCode(t, err, 10001)
	})

	// 确认排序稳定：desc(occurred_at) 下最新一条在前
	rows, _, err := svc.List(ctx, service.AuditFilter{}, 1, 3)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	_ = client
	for i := 1; i < len(rows); i++ {
		if rows[i-1].OccurredAt.Before(rows[i].OccurredAt) {
			t.Fatalf("未按 occurred_at 倒序：%v 早于 %v", rows[i-1].OccurredAt, rows[i].OccurredAt)
		}
	}
}

// seedAuditAt 直接写库并指定 occurred_at：保留期测试需要「变老」的记录，
// 而 Schema 的 occurred_at 是 Immutable，无法通过更新回溯。
func seedAuditAt(t *testing.T, client *ent.Client, at time.Time, i int) {
	t.Helper()
	_, err := client.AuditLog.Create().
		SetOccurredAt(at).
		SetActorUsername("u").
		SetActorRole("admin").
		SetAction("user.create").
		SetResourceType("user").
		SetResourceID("").
		SetMethod("POST").
		SetRoute("/v1/users").
		SetStatusCode(200).
		SetResult("success").
		SetIP("127.0.0.1").
		Save(context.Background())
	if err != nil {
		t.Fatalf("seed audit #%d failed: %v", i, err)
	}
}

// 边界语义：OccurredAtLT 严格小于，cutoff 当刻及之后的记录必须保留。
func TestAuditService_PurgeBeforeKeepsBoundary(t *testing.T) {
	svc, client := newAuditFixture(t)
	ctx := context.Background()

	cutoff := time.Now().Truncate(time.Second)
	seedAuditAt(t, client, cutoff.Add(-time.Hour), 0)
	seedAuditAt(t, client, cutoff, 1)
	seedAuditAt(t, client, cutoff.Add(time.Hour), 2)

	n, err := svc.PurgeBefore(ctx, cutoff)
	if err != nil {
		t.Fatalf("PurgeBefore failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("PurgeBefore 删除 %d 条, want 1（仅严格早于 cutoff 的那条）", n)
	}

	remaining, err := client.AuditLog.Query().All(ctx)
	if err != nil {
		t.Fatalf("查库失败: %v", err)
	}
	if len(remaining) != 2 {
		t.Fatalf("剩余 %d 条, want 2（cutoff 当刻与之后必须保留）", len(remaining))
	}
	for _, row := range remaining {
		if row.OccurredAt.Before(cutoff) {
			t.Errorf("残留了过期记录 %v", row.OccurredAt)
		}
	}
}

// 大批量必须分批删完，不能因为单次 LIMIT 只删掉第一批。
func TestAuditService_PurgeBeforeDeletesInBatches(t *testing.T) {
	svc, client := newAuditFixture(t)
	ctx := context.Background()

	now := time.Now()
	const total = 620 // 超过单批上限（500），确保循环真的跑第二轮
	for i := 0; i < total; i++ {
		seedAuditAt(t, client, now.Add(-24*time.Hour), i)
	}

	n, err := svc.PurgeBefore(ctx, now)
	if err != nil {
		t.Fatalf("PurgeBefore failed: %v", err)
	}
	if n != total {
		t.Fatalf("删除 %d 条, want %d", n, total)
	}

	left, err := client.AuditLog.Query().Count(ctx)
	if err != nil {
		t.Fatalf("计数失败: %v", err)
	}
	if left != 0 {
		t.Fatalf("剩余 %d 条, want 0", left)
	}
}

// 非法客户端必须返回错误而不是 panic —— 中间件依赖「失败只记日志」。
func TestAuditService_RecordOnBrokenClientReturnsError(t *testing.T) {
	_, client := newAuditFixture(t)
	client.Close()

	svc := service.NewAuditService(client)
	e := newAuditEntry("user.create", "success")
	if _, err := svc.Record(context.Background(), e); err == nil {
		t.Fatal("连接已关闭时 Record 应返回错误")
	}
}

func TestAuditService_ListRejectsInvalidResult(t *testing.T) {
	svc, _ := newAuditFixture(t)
	_, _, err := svc.List(context.Background(), service.AuditFilter{Result: "nope"}, 1, 20)
	assertServiceCode(t, err, 10001)
}
