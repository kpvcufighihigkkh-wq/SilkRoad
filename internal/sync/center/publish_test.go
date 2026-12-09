package center_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/sync/center"
	"github.com/yourusername/igh-silkroad/internal/sync/models"
)

// 数据集落地后必须触发一次实时推送，载荷按表统计成功条数（ADR-13）。
func TestHandleUpload_PublishesAppliedTables(t *testing.T) {
	client := setupTestClient(t)
	handler := center.NewUploadHandler(client)

	type event struct {
		name string
		data map[string]any
	}
	var events []event
	handler.SetPublisher(func(name string, data any) {
		m, _ := data.(map[string]any)
		events = append(events, event{name: name, data: m})
	})

	id := uuid.New()
	resp, err := handler.HandleUpload(context.Background(), &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "lots", Operation: "create", ID: id,
			Data: map[string]interface{}{
				"id":               id.String(),
				"lot_number":       "LOT-WS-1",
				"product_type":     "FDY",
				"planned_quantity": 10,
				"status":           "in_progress",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d", resp.Applied)
	}

	if len(events) != 1 || events[0].name != "data.applied" {
		t.Fatalf("events = %+v", events)
	}
	tables, _ := events[0].data["tables"].(map[string]int)
	if tables["lots"] != 1 {
		t.Errorf("tables = %+v, want lots:1", events[0].data["tables"])
	}
	if events[0].data["applied"] != 1 {
		t.Errorf("applied = %v", events[0].data["applied"])
	}
}

// 整批被拒不应推送：看板刷新的是「有新数据」，不是「有人尝试上传」。
func TestHandleUpload_NoPublishWhenAllRejected(t *testing.T) {
	client := setupTestClient(t)
	handler := center.NewUploadHandler(client)

	published := false
	handler.SetPublisher(func(string, any) { published = true })

	id := uuid.New()
	resp, err := handler.HandleUpload(context.Background(), &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "unknown_table", Operation: "create", ID: id,
			Data: map[string]interface{}{"id": id.String()},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Rejected != 1 {
		t.Fatalf("rejected = %d", resp.Rejected)
	}
	if published {
		t.Fatal("全批被拒时不应推送")
	}
}
