package center_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/sync/models"
)

// 告警上传必须是幂等 upsert：重传不改首次触发时间，解除更新状态。
func TestUploadAlarm_UpsertsAndResolves(t *testing.T) {
	client := setupTestClient(t)
	ctx := context.Background()
	id := uuid.New()
	firedAt := time.Now().Add(-time.Hour).Truncate(time.Second)

	base := map[string]interface{}{
		"id":        id.String(),
		"rule_code": "ALM-1",
		"device":    "plc-1",
		"point":     "status/Alarm",
		"level":     "warning",
		"message":   "卡丝",
		"value":     "1",
		"status":    "active",
		"fired_at":  firedAt.Format(time.RFC3339),
	}
	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "alarms", Operation: "create", ID: id, Data: base,
	})
	if resp.Applied != 1 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}

	row, err := client.Alarm.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.Status != "active" || row.RuleCode != "ALM-1" || row.Message != "卡丝" {
		t.Fatalf("unexpected row: %+v", row)
	}
	if !row.FiredAt.UTC().Equal(firedAt.UTC()) {
		t.Errorf("FiredAt = %v, want %v", row.FiredAt, firedAt)
	}

	// 解除后重传：状态与解除时间更新，首次触发时间不变。
	resolved := map[string]interface{}{
		"id":          id.String(),
		"rule_code":   "ALM-1",
		"device":      "plc-1",
		"point":       "status/Alarm",
		"level":       "warning",
		"status":      "resolved",
		"fired_at":    time.Now().Format(time.RFC3339), // 重传带了新的 fired_at，必须被忽略
		"resolved_at": time.Now().Format(time.RFC3339),
	}
	resp = uploadEntries(t, client, models.UploadEntry{
		Table: "alarms", Operation: "create", ID: id, Data: resolved,
	})
	if resp.Applied != 1 || resp.Rejected != 0 {
		t.Fatalf("resolve applied=%d rejected=%d errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}

	row, err = client.Alarm.Get(ctx, id)
	if err != nil {
		t.Fatalf("get after resolve: %v", err)
	}
	if row.Status != "resolved" || row.ResolvedAt.IsZero() {
		t.Fatalf("unexpected resolved row: %+v", row)
	}
	if !row.FiredAt.UTC().Equal(firedAt.UTC()) {
		t.Errorf("FiredAt 被重传改写: %v, want %v", row.FiredAt, firedAt)
	}
}

// 缺少规则编码/设备/点位的告警载荷必须被拒，不能落一条无法定位的告警。
func TestUploadAlarm_RejectsMissingIdentity(t *testing.T) {
	client := setupTestClient(t)
	id := uuid.New()
	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "alarms", Operation: "create", ID: id,
		Data: map[string]interface{}{"id": id.String(), "device": "plc-1", "point": "p"},
	})
	if resp.Rejected != 1 || resp.Applied != 0 {
		t.Fatalf("applied=%d rejected=%d", resp.Applied, resp.Rejected)
	}
}
