package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/grade"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// intPtr 生成 *int。boolPtr 复用 user_test.go 中已有的同名 helper。
func intPtr(i int) *int { return &i }

// strPtr 生成 *string。
func strPtr(s string) *string { return &s }

// assertServiceCode 断言错误是带指定业务码的 ServiceError。
func assertServiceCode(t *testing.T, err error, wantCode int) {
	t.Helper()

	if err == nil {
		t.Fatalf("期望错误码 %d，实际成功", wantCode)
	}
	var svcErr *service.ServiceError
	if !errors.As(err, &svcErr) {
		t.Fatalf("期望 *service.ServiceError（码 %d），实际 %T: %v", wantCode, err, err)
	}
	if svcErr.Code != wantCode {
		t.Fatalf("错误码 = %d，期望 %d（消息：%s）", svcErr.Code, wantCode, svcErr.Message)
	}
}

// newGradeDictionaryFixture 返回服务与底层 client，便于直接查库验证落库结果。
func newGradeDictionaryFixture(t *testing.T) (*service.GradeDictionaryService, *ent.Client) {
	t.Helper()
	client := newTestClient(t)
	return service.NewGradeDictionaryService(client), client
}

func TestGradeDictionary_CreatePersists(t *testing.T) {
	svc, client := newGradeDictionaryFixture(t)
	ctx := context.Background()

	got, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType:   "sorting",
		GradeCode:   "A",
		GradeName:   "一级",
		Description: "分拣最高等级",
		SortOrder:   2,
	})
	if err != nil {
		t.Fatalf("CreateGradeDefinition: %v", err)
	}

	if got.ID == "" {
		t.Fatal("响应缺少 id")
	}
	if got.GradeType != "sorting" || got.GradeCode != "A" {
		t.Errorf("type/code = %s/%s，期望 sorting/A", got.GradeType, got.GradeCode)
	}
	if got.GradeName != "一级" || got.Description != "分拣最高等级" || got.SortOrder != 2 {
		t.Errorf("字段未按请求写入: %+v", got)
	}
	if !got.IsActive {
		t.Error("新建等级定义应默认启用")
	}

	// 响应可能是内存构造的，必须回查数据库确认真的落库（含 is_active）。
	id, err := uuid.Parse(got.ID)
	if err != nil {
		t.Fatalf("响应 id 不是合法 UUID: %v", err)
	}
	row, err := client.Grade.Get(ctx, id)
	if err != nil {
		t.Fatalf("回查等级定义失败: %v", err)
	}
	if row.GradeCode != "A" || row.GradeName != "一级" || !row.IsActive {
		t.Errorf("落库结果不符: %+v", row)
	}
}

func TestGradeDictionary_CreateValidation(t *testing.T) {
	cases := []struct {
		name string
		req  service.CreateGradeDefinitionRequest
	}{
		{"非法 grade_type", service.CreateGradeDefinitionRequest{
			GradeType: "other", GradeCode: "A", GradeName: "一级",
		}},
		{"grade_code 为空", service.CreateGradeDefinitionRequest{
			GradeType: "sorting", GradeCode: "", GradeName: "一级",
		}},
		{"grade_code 超长（21 字符）", service.CreateGradeDefinitionRequest{
			GradeType: "sorting", GradeCode: strings.Repeat("A", 21), GradeName: "一级",
		}},
		{"grade_name 为空", service.CreateGradeDefinitionRequest{
			GradeType: "sorting", GradeCode: "A", GradeName: "",
		}},
		{"grade_name 超长（51 个中文字，>50 字节）", service.CreateGradeDefinitionRequest{
			GradeType: "sorting", GradeCode: "A", GradeName: strings.Repeat("级", 51),
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, client := newGradeDictionaryFixture(t)

			_, err := svc.CreateGradeDefinition(context.Background(), &tc.req)
			assertServiceCode(t, err, 10001)

			// 校验失败的请求不得留下半截数据
			n, countErr := client.Grade.Query().Count(context.Background())
			if countErr != nil {
				t.Fatalf("count: %v", countErr)
			}
			if n != 0 {
				t.Errorf("校验失败后写入 %d 行，期望 0", n)
			}
		})
	}
}

// 长度边界与 schema 的 MaxLen 同口径：按字节计。
// 20 字节编码、50 字节名称必须能创建；7 个中文字（21 字节）的编码必须被
// 服务层以 10001 拒绝，而不是让 ent 的原始校验错误冒成 500。
func TestGradeDictionary_CreateLengthBoundaries(t *testing.T) {
	svc, _ := newGradeDictionaryFixture(t)
	ctx := context.Background()

	if _, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "knitting",
		GradeCode: strings.Repeat("A", 20),
		GradeName: strings.Repeat("N", 50),
	}); err != nil {
		t.Fatalf("20 字节编码 / 50 字节名称应当通过: %v", err)
	}

	_, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "knitting",
		GradeCode: strings.Repeat("等", 7), // 21 字节
		GradeName: "超长编码",
	})
	assertServiceCode(t, err, 10001)
}

func TestGradeDictionary_CreateDuplicateRejected(t *testing.T) {
	svc, client := newGradeDictionaryFixture(t)
	ctx := context.Background()

	base := service.CreateGradeDefinitionRequest{
		GradeType: "sorting", GradeCode: "A", GradeName: "一级",
	}
	if _, err := svc.CreateGradeDefinition(ctx, &base); err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}

	_, err := svc.CreateGradeDefinition(ctx, &base)
	assertServiceCode(t, err, 40003)

	n, err := client.Grade.Query().
		Where(grade.GradeTypeEQ(grade.GradeTypeSorting), grade.GradeCodeEQ("A")).
		Count(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("(sorting,A) 行数 = %d，期望 1（重复创建不得落第二行）", n)
	}

	// 复合唯一：同一 code 在另一套体系里是合法的新行
	if _, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "vision", GradeCode: "A", GradeName: "外观一级",
	}); err != nil {
		t.Errorf("不同 grade_type 复用同一 code 应当允许: %v", err)
	}
}

func TestGradeDictionary_UpdateAllowedFields(t *testing.T) {
	svc, client := newGradeDictionaryFixture(t)
	ctx := context.Background()

	created, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "sorting", GradeCode: "B", GradeName: "二级",
		Description: "旧描述", SortOrder: 5,
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	got, err := svc.UpdateGradeDefinition(ctx, created.ID, &service.UpdateGradeDefinitionRequest{
		GradeName:   strPtr("二级(改)"),
		Description: strPtr("新描述"),
		SortOrder:   intPtr(9),
		IsActive:    boolPtr(false),
	})
	if err != nil {
		t.Fatalf("UpdateGradeDefinition: %v", err)
	}

	if got.GradeName != "二级(改)" || got.Description != "新描述" || got.SortOrder != 9 || got.IsActive {
		t.Errorf("响应字段未更新: %+v", got)
	}

	id, _ := uuid.Parse(created.ID)
	row, err := client.Grade.Get(ctx, id)
	if err != nil {
		t.Fatalf("回查: %v", err)
	}
	if row.GradeName != "二级(改)" || row.Description != "新描述" || row.SortOrder != 9 || row.IsActive {
		t.Errorf("落库字段未更新: %+v", row)
	}
	// 业务字符串引用着 type/code，更新路径必须原样保留
	if string(row.GradeType) != "sorting" || row.GradeCode != "B" {
		t.Errorf("type/code 被更新改动了: %s/%s", row.GradeType, row.GradeCode)
	}
}

// Description 用指针表达三态：nil 不改、非 nil 写入（空串 = 清空）。
func TestGradeDictionary_UpdateDescriptionTriState(t *testing.T) {
	svc, client := newGradeDictionaryFixture(t)
	ctx := context.Background()

	created, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "weight", GradeCode: "W1", GradeName: "重量一级",
		Description: "保留我",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	id, _ := uuid.Parse(created.ID)

	// 只改名称：描述必须保留
	if _, err := svc.UpdateGradeDefinition(ctx, created.ID, &service.UpdateGradeDefinitionRequest{
		GradeName: strPtr("重量一级改"),
	}); err != nil {
		t.Fatalf("update name: %v", err)
	}
	row, _ := client.Grade.Get(ctx, id)
	if row.Description != "保留我" {
		t.Errorf("Description = %q，期望保留 %q（nil 表示不改）", row.Description, "保留我")
	}

	// 显式空串：清空
	if _, err := svc.UpdateGradeDefinition(ctx, created.ID, &service.UpdateGradeDefinitionRequest{
		Description: strPtr(""),
	}); err != nil {
		t.Fatalf("clear description: %v", err)
	}
	row, _ = client.Grade.Get(ctx, id)
	if row.Description != "" {
		t.Errorf("Description = %q，期望被清空", row.Description)
	}
}

func TestGradeDictionary_UpdateErrors(t *testing.T) {
	svc, client := newGradeDictionaryFixture(t)
	ctx := context.Background()

	created, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "final", GradeCode: "F1", GradeName: "最终一级",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	t.Run("非法 UUID", func(t *testing.T) {
		_, err := svc.UpdateGradeDefinition(ctx, "not-a-uuid", &service.UpdateGradeDefinitionRequest{
			GradeName: strPtr("x"),
		})
		assertServiceCode(t, err, 10001)
	})

	t.Run("不存在", func(t *testing.T) {
		_, err := svc.UpdateGradeDefinition(ctx, uuid.NewString(), &service.UpdateGradeDefinitionRequest{
			GradeName: strPtr("x"),
		})
		assertServiceCode(t, err, 40001)
	})

	t.Run("名称置空", func(t *testing.T) {
		_, err := svc.UpdateGradeDefinition(ctx, created.ID, &service.UpdateGradeDefinitionRequest{
			GradeName: strPtr(""),
		})
		assertServiceCode(t, err, 10001)

		id, _ := uuid.Parse(created.ID)
		row, getErr := client.Grade.Get(ctx, id)
		if getErr != nil {
			t.Fatalf("回查: %v", getErr)
		}
		if row.GradeName != "最终一级" {
			t.Errorf("GradeName = %q，期望保持不变", row.GradeName)
		}
	})

	// 整体回传但未改任何可改字段：应成功返回当前行，而不是因「没有列可更新」报错。
	t.Run("空更新不改字段", func(t *testing.T) {
		row, err := svc.UpdateGradeDefinition(ctx, created.ID, &service.UpdateGradeDefinitionRequest{})
		if err != nil {
			t.Fatalf("空更新应当成功: %v", err)
		}
		if row.GradeName != "最终一级" || row.GradeType != "final" || row.GradeCode != "F1" {
			t.Errorf("空更新改动了字段: %+v", row)
		}
	})
}

func TestGradeDictionary_ListFilters(t *testing.T) {
	svc, _ := newGradeDictionaryFixture(t)
	ctx := context.Background()

	seed := []service.CreateGradeDefinitionRequest{
		{GradeType: "sorting", GradeCode: "A", GradeName: "分拣A", SortOrder: 2},
		{GradeType: "sorting", GradeCode: "B", GradeName: "分拣B", SortOrder: 1},
		{GradeType: "vision", GradeCode: "A", GradeName: "外观A", SortOrder: 0},
		{GradeType: "weight", GradeCode: "C", GradeName: "重量C", SortOrder: 0},
	}
	ids := make(map[string]string, len(seed))
	for i := range seed {
		row, err := svc.CreateGradeDefinition(ctx, &seed[i])
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		ids[seed[i].GradeType+"/"+seed[i].GradeCode] = row.ID
	}

	// 停用外观 A，用于验证 is_active 过滤
	if _, err := svc.UpdateGradeDefinition(ctx, ids["vision/A"], &service.UpdateGradeDefinitionRequest{
		IsActive: boolPtr(false),
	}); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	t.Run("不过滤返回全部并按类型、排序号排列", func(t *testing.T) {
		rows, err := svc.ListGradeDefinitions(ctx, service.GradeDefinitionFilter{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(rows) != 4 {
			t.Fatalf("行数 = %d，期望 4", len(rows))
		}
		// 同一类型内 sort_order 升序：sorting/B(1) 必须在 sorting/A(2) 之前
		var sorting []string
		for _, r := range rows {
			if r.GradeType == "sorting" {
				sorting = append(sorting, r.GradeCode)
			}
		}
		if len(sorting) != 2 || sorting[0] != "B" || sorting[1] != "A" {
			t.Errorf("sorting 顺序 = %v，期望 [B A]（按 sort_order 升序）", sorting)
		}
	})

	t.Run("按 grade_type 过滤", func(t *testing.T) {
		rows, err := svc.ListGradeDefinitions(ctx, service.GradeDefinitionFilter{GradeType: "sorting"})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(rows) != 2 {
			t.Errorf("行数 = %d，期望 2", len(rows))
		}
	})

	t.Run("按 is_active=true 过滤", func(t *testing.T) {
		rows, err := svc.ListGradeDefinitions(ctx, service.GradeDefinitionFilter{IsActive: boolPtr(true)})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(rows) != 3 {
			t.Errorf("行数 = %d，期望 3", len(rows))
		}
		for _, r := range rows {
			if !r.IsActive {
				t.Errorf("出现停用行: %+v", r)
			}
		}
	})

	t.Run("按 is_active=false 过滤", func(t *testing.T) {
		rows, err := svc.ListGradeDefinitions(ctx, service.GradeDefinitionFilter{IsActive: boolPtr(false)})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(rows) != 1 || rows[0].GradeCode != "A" || rows[0].GradeType != "vision" {
			t.Errorf("结果 = %+v，期望仅 vision/A", rows)
		}
	})

	t.Run("组合过滤命中零行", func(t *testing.T) {
		rows, err := svc.ListGradeDefinitions(ctx, service.GradeDefinitionFilter{
			GradeType: "vision", IsActive: boolPtr(true),
		})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(rows) != 0 {
			t.Errorf("行数 = %d，期望 0", len(rows))
		}
	})

	t.Run("非法 grade_type", func(t *testing.T) {
		_, err := svc.ListGradeDefinitions(ctx, service.GradeDefinitionFilter{GradeType: "nope"})
		assertServiceCode(t, err, 10001)
	})
}
