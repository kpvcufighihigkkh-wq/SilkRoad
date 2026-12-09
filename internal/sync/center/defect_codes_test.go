package center_test

import (
	"context"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/service"
	"github.com/yourusername/igh-silkroad/internal/sync/center"
	"github.com/yourusername/igh-silkroad/internal/sync/models"
)

// 停用的缺陷代码必须从下发行里消失（EDGE-024）。
func TestBaseDataProvider_DefectCodesExcludeDeactivated(t *testing.T) {
	client := setupTestClient(t)
	ctx := context.Background()

	svc := service.NewDefectCodeService(client)
	provider := center.NewBaseDataProvider(client)

	active, err := svc.CreateDefectCode(ctx, &service.CreateDefectCodeRequest{
		Code: "SYNC-DEF-A", Name: "毛丝", Category: "外观", AutoGrade: "A", SortOrder: 10,
	})
	if err != nil {
		t.Fatalf("create active: %v", err)
	}
	stopped, err := svc.CreateDefectCode(ctx, &service.CreateDefectCodeRequest{
		Code: "SYNC-DEF-OFF", Name: "已停用",
	})
	if err != nil {
		t.Fatalf("create stopped: %v", err)
	}
	if _, err := svc.UpdateDefectCode(ctx, stopped.ID, &service.UpdateDefectCodeRequest{
		IsActive: boolPtr(false),
	}); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	resp, err := provider.HandlePullRequest(ctx, &models.BaseDataPullRequest{
		EdgeID: "edge-defect-codes",
		Tables: []string{"defect_codes"},
	})
	if err != nil {
		t.Fatalf("HandlePullRequest: %v", err)
	}

	rows := resp.Data["defect_codes"]
	byCode := make(map[string]map[string]interface{}, len(rows))
	for _, row := range rows {
		code, _ := row["code"].(string)
		byCode[code] = row
	}

	if _, ok := byCode["SYNC-DEF-OFF"]; ok {
		t.Error("停用的缺陷代码仍被下发")
	}
	got, ok := byCode["SYNC-DEF-A"]
	if !ok {
		t.Fatal("启用的缺陷代码未下发")
	}
	if got["name"] != "毛丝" || got["auto_grade"] != "A" || got["sort_order"] != 10 {
		t.Errorf("下发内容不符: %+v", got)
	}
	if got["id"] != active.ID {
		t.Errorf("id = %v, want Center UUID %s", got["id"], active.ID)
	}
}
