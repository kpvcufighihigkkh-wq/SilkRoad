package service_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 同一规则反复命中必须复用同一条活跃告警，只刷新触发值。
func TestAlarmService_FireIsIdempotentWhileActive(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewAlarmService(client)
	ctx := context.Background()

	first, err := svc.Fire(ctx, "ALM-1", "plc-1", "status/Alarm", "warning", "卡丝", int16(1))
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	second, err := svc.Fire(ctx, "ALM-1", "plc-1", "status/Alarm", "critical", "卡丝", int16(3))
	if err != nil {
		t.Fatalf("fire again: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("重复命中应复用告警：first=%s second=%s", first.ID, second.ID)
	}
	if second.Level != "critical" || second.Value != "3" {
		t.Fatalf("应刷新级别与触发值: %+v", second)
	}
	if !second.FiredAt.Equal(first.FiredAt) {
		t.Errorf("首次触发时间不应被改写")
	}

	rows, err := svc.ListAlarms(ctx, service.AlarmFilter{Status: "active"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("active alarms = %d, want 1", len(rows))
	}
}

// 解除后再次命中是新故障，必须新建一条。
func TestAlarmService_ResolveThenFireCreatesNew(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewAlarmService(client)
	ctx := context.Background()

	first, err := svc.Fire(ctx, "ALM-2", "plc-1", "status/Alarm", "warning", "卡丝", 1)
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	ok, err := svc.Resolve(ctx, "ALM-2", "plc-1", "status/Alarm")
	if err != nil || !ok {
		t.Fatalf("resolve: ok=%v err=%v", ok, err)
	}
	// 重复解除是幂等的
	if ok, err := svc.Resolve(ctx, "ALM-2", "plc-1", "status/Alarm"); err != nil || ok {
		t.Fatalf("second resolve: ok=%v err=%v", ok, err)
	}

	second, err := svc.Fire(ctx, "ALM-2", "plc-1", "status/Alarm", "warning", "卡丝", 1)
	if err != nil {
		t.Fatalf("fire again: %v", err)
	}
	if second.ID == first.ID {
		t.Fatal("解除后再次命中应新建告警")
	}

	all, err := svc.ListAlarms(ctx, service.AlarmFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("alarms = %d, want 2", len(all))
	}
}

func TestAlarmService_ResolveByID(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewAlarmService(client)
	ctx := context.Background()

	row, err := svc.Fire(ctx, "ALM-3", "plc-1", "status/Alarm", "", "告警", 1)
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	if row.Level != "warning" {
		t.Errorf("Level = %q, want 默认 warning", row.Level)
	}

	resolved, err := svc.ResolveByID(ctx, row.ID)
	if err != nil {
		t.Fatalf("resolve by id: %v", err)
	}
	if resolved.Status != "resolved" || resolved.ResolvedAt == nil {
		t.Fatalf("unexpected resolved: %+v", resolved)
	}
	// 再解除一次保持幂等
	if again, err := svc.ResolveByID(ctx, row.ID); err != nil || again.Status != "resolved" {
		t.Fatalf("second resolve: %+v err=%v", again, err)
	}

	if _, err := svc.ResolveByID(ctx, uuid.NewString()); err == nil {
		t.Fatal("missing alarm should be rejected")
	}
	_, err = svc.ResolveByID(ctx, "not-a-uuid")
	if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 10001 {
		t.Fatalf("invalid id: want ServiceError(10001), got %#v", err)
	}
}

func TestAlarmService_RejectsInvalidLevel(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewAlarmService(client)
	if _, err := svc.Fire(context.Background(), "R", "d", "p", "fatal", "", 1); err == nil {
		t.Fatal("invalid level should be rejected")
	}
}

// 配置 Webhook 后，触发与解除都应异步投递 JSON。
func TestAlarmService_WebhookDeliversFireAndResolve(t *testing.T) {
	var mu sync.Mutex
	var events []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode: %v", err)
		}
		mu.Lock()
		events = append(events, payload)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	client := newTestClient(t)
	svc := service.NewAlarmServiceWithWebhook(client, srv.URL)
	ctx := context.Background()

	row, err := svc.Fire(ctx, "ALM-W", "plc-1", "status/Alarm", "critical", "卡丝", 1)
	if err != nil {
		t.Fatalf("fire: %v", err)
	}
	if _, err := svc.ResolveByID(ctx, row.ID); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("webhook events = %d, want 2", len(events))
	}
	// 投递是异步的，到达顺序不保证；只校验两类事件都到了。
	byEvent := make(map[string]map[string]any, len(events))
	for _, ev := range events {
		if name, ok := ev["event"].(string); ok {
			byEvent[name] = ev
		}
	}
	fired, ok := byEvent["alarm.fired"]
	if !ok {
		t.Fatalf("缺少 alarm.fired: %+v", events)
	}
	if _, ok := byEvent["alarm.resolved"]; !ok {
		t.Fatalf("缺少 alarm.resolved: %+v", events)
	}
	if fired["rule_code"] != "ALM-W" || fired["level"] != "critical" {
		t.Errorf("payload = %+v", fired)
	}
}
