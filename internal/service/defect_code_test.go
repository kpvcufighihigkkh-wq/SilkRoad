package service_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/service"
)

func TestDefectCodeService_CreateAndList(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewDefectCodeService(client)
	ctx := context.Background()

	created, err := svc.CreateDefectCode(ctx, &service.CreateDefectCodeRequest{
		Code:      "  DYE-COLOR  ",
		Name:      "色差",
		Category:  "外观",
		AutoGrade: "A",
		SortOrder: 10,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Code != "DYE-COLOR" || !created.IsActive {
		t.Fatalf("unexpected created: %+v", created)
	}

	rows, err := svc.ListDefectCodes(ctx, service.DefectCodeFilter{Category: "外观"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].Code != "DYE-COLOR" {
		t.Fatalf("rows = %+v", rows)
	}
}

// 重复编码必须映射为业务冲突而不是 500。
func TestDefectCodeService_DuplicateCodeRejected(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewDefectCodeService(client)
	ctx := context.Background()

	req := &service.CreateDefectCodeRequest{Code: "DUP-1", Name: "重复"}
	if _, err := svc.CreateDefectCode(ctx, req); err != nil {
		t.Fatalf("create: %v", err)
	}

	_, err := svc.CreateDefectCode(ctx, req)
	if err == nil {
		t.Fatal("duplicate code should be rejected")
	}
	if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 40003 {
		t.Fatalf("want ServiceError(40003), got %#v", err)
	}
}

func TestDefectCodeService_UpdateAndDeactivate(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewDefectCodeService(client)
	ctx := context.Background()

	created, err := svc.CreateDefectCode(ctx, &service.CreateDefectCodeRequest{
		Code: "UPD-1", Name: "旧名称", Category: "外观",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	name := "新名称"
	inactive := false
	empty := ""
	updated, err := svc.UpdateDefectCode(ctx, created.ID, &service.UpdateDefectCodeRequest{
		Name: &name, IsActive: &inactive, Category: &empty,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Name != "新名称" || updated.IsActive {
		t.Fatalf("unexpected updated: %+v", updated)
	}
	if updated.Category != "" {
		t.Errorf("Category = %q, want empty（显式空串应清空）", updated.Category)
	}

	if _, err := svc.UpdateDefectCode(ctx, uuid.NewString(), &service.UpdateDefectCodeRequest{Name: &name}); err == nil {
		t.Fatal("missing id should be rejected")
	} else if svcErr, ok := err.(*service.ServiceError); !ok || svcErr.Code != 40001 {
		t.Fatalf("want ServiceError(40001), got %#v", err)
	}
}

func TestDefectCodeService_ValidatesInput(t *testing.T) {
	client := newTestClient(t)
	svc := service.NewDefectCodeService(client)
	ctx := context.Background()

	if _, err := svc.CreateDefectCode(ctx, &service.CreateDefectCodeRequest{Code: " ", Name: "x"}); err == nil {
		t.Fatal("empty code should be rejected")
	}
	if _, err := svc.CreateDefectCode(ctx, &service.CreateDefectCodeRequest{Code: "OK", Name: " "}); err == nil {
		t.Fatal("empty name should be rejected")
	}
}
