package center_test

import (
	"context"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/service"
	"github.com/yourusername/igh-silkroad/internal/sync/center"
	"github.com/yourusername/igh-silkroad/internal/sync/models"
)

// pullGradeRows 拉取 grades 基础数据，返回 grade_code → 行内容 的映射与原始顺序。
func pullGradeRows(t *testing.T, provider *center.BaseDataProvider) (map[string]map[string]interface{}, []string) {
	t.Helper()

	resp, err := provider.HandlePullRequest(context.Background(), &models.BaseDataPullRequest{
		EdgeID: "edge-grades",
		Tables: []string{"grades"},
	})
	if err != nil {
		t.Fatalf("HandlePullRequest: %v", err)
	}

	rows := resp.Data["grades"]
	byCode := make(map[string]map[string]interface{}, len(rows))
	order := make([]string, 0, len(rows))
	for _, row := range rows {
		code, _ := row["grade_code"].(string)
		byCode[code] = row
		order = append(order, code)
	}
	return byCode, order
}

// 停用后的等级定义必须从 Center 下发的 grades 中消失。
//
// 这是 V6-P3 的闭环验收：过去等级字典只能靠 seed 与同步下发，管理员没有
// 任何停用入口；新增 PUT /v1/grade-definitions 后，is_active=false 必须
// 立即体现在 provider 的 getGrades 过滤上，否则「停用」只是库里的一个字段，
// 边端仍会按旧字典继续落地。
//
// 不按总行数断言：setupTestClient 的共享内存库可能残留其它用例的数据，
// 因此只钉本次创建的两条（activeCodes / inactiveCode）的成员关系与顺序。
func TestBaseDataProvider_GradesExcludeDeactivated(t *testing.T) {
	client := setupTestClient(t)
	ctx := context.Background()

	svc := service.NewGradeDictionaryService(client)
	provider := center.NewBaseDataProvider(client)

	mk := func(gradeType, code, name string, sortOrder int) *service.GradeDefinitionResponse {
		t.Helper()
		row, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
			GradeType: gradeType,
			GradeCode: code,
			GradeName: name,
			SortOrder: sortOrder,
		})
		if err != nil {
			t.Fatalf("CreateGradeDefinition(%s/%s): %v", gradeType, code, err)
		}
		return row
	}

	// 两条启用（sort_order 故意倒序创建），一条建后即停用
	first := mk("sorting", "SYNC-GRADE-B", "同步B", 20)
	mk("sorting", "SYNC-GRADE-A", "同步A", 10)
	stopped := mk("vision", "SYNC-GRADE-OFF", "已停用", 0)

	if _, err := svc.UpdateGradeDefinition(ctx, stopped.ID, &service.UpdateGradeDefinitionRequest{
		IsActive: boolPtr(false),
	}); err != nil {
		t.Fatalf("停用失败: %v", err)
	}

	byCode, order := pullGradeRows(t, provider)

	if _, ok := byCode["SYNC-GRADE-OFF"]; ok {
		t.Error("停用的等级仍被下发：Edge 会按已停用字典继续落地")
	}
	if _, ok := byCode["SYNC-GRADE-A"]; !ok {
		t.Error("启用的等级未下发")
	}
	if _, ok := byCode["SYNC-GRADE-B"]; !ok {
		t.Error("启用的等级未下发")
	}

	// provider 按 sort_order 升序：A(10) 必须排在 B(20) 之前
	idxA, idxB := indexOf(order, "SYNC-GRADE-A"), indexOf(order, "SYNC-GRADE-B")
	if idxA < 0 || idxB < 0 || idxA > idxB {
		t.Errorf("下发顺序 = %v，期望 SYNC-GRADE-A 在 SYNC-GRADE-B 之前（按 sort_order 升序）", order)
	}

	// 再停用一条仍在启用的：下一次拉取同样必须看不到
	if _, err := svc.UpdateGradeDefinition(ctx, first.ID, &service.UpdateGradeDefinitionRequest{
		IsActive: boolPtr(false),
	}); err != nil {
		t.Fatalf("再次停用失败: %v", err)
	}
	byCode, _ = pullGradeRows(t, provider)
	if _, ok := byCode["SYNC-GRADE-B"]; ok {
		t.Error("停用后 provider 仍下发 SYNC-GRADE-B")
	}
	if _, ok := byCode["SYNC-GRADE-A"]; !ok {
		t.Error("未停用的 SYNC-GRADE-A 不应消失")
	}
}

// indexOf 返回 s 在切片中的下标，缺失返回 -1。
func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

// boolPtr 生成 *bool（sync/center 测试包内的局部 helper）。
func boolPtr(b bool) *bool { return &b }
