package service_test

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/google/uuid"

	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbin"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbingrade"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// 质检必须留下历史记录：同一丝饼质检两次 → 两条 BobbinGrade
func TestInspectBobbin_AppendsGradeHistory(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)

	lotRow, err := client.Lot.Create().
		SetLotNumber("LOT-INSPECT-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("create lot: %v", err)
	}
	bobbinRow, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-INSPECT-1").
		SetLotID(lotRow.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx)
	if err != nil {
		t.Fatalf("create bobbin: %v", err)
	}

	if err := svc.InspectBobbin(ctx, bobbinRow.ID.String(), &service.InspectBobbinRequest{Grade: "A"}); err != nil {
		t.Fatalf("first inspect: %v", err)
	}
	if err := svc.InspectBobbin(ctx, bobbinRow.ID.String(), &service.InspectBobbinRequest{Grade: "B"}); err != nil {
		t.Fatalf("second inspect: %v（重检不得因唯一约束失败）", err)
	}

	n, err := client.BobbinGrade.Query().
		Where(bobbingrade.BobbinIDEQ(bobbinRow.ID)).
		Count(ctx)
	if err != nil {
		t.Fatalf("count grades: %v", err)
	}
	if n != 2 {
		t.Errorf("质检记录数 = %d, want 2（应保留历史，不覆盖）", n)
	}
}

// 现场陈述的合格性必须透传，不得被丢弃。
//
// is_qualified 是三态：NULL=未陈述 / false / true（见 schema/bobbingrade.go 的
// Optional().Nillable()）。若 InspectBobbin 不设该列，评级 C/D 的质检也会落成
// NULL —— 一张只增不改的「历史事实」表里丢掉现场结论，且永远无法补回。
// 这里用「不合格」的显式入参验证透传：删掉 SetNillableIsQualified，测试必红。
func TestInspectBobbin_PassesThroughIsQualified(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)

	lotRow, err := client.Lot.Create().
		SetLotNumber("LOT-INSPECT-QUAL").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("create lot: %v", err)
	}
	bobbinRow, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-INSPECT-QUAL").
		SetLotID(lotRow.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx)
	if err != nil {
		t.Fatalf("create bobbin: %v", err)
	}

	notQualified := false
	if err := svc.InspectBobbin(ctx, bobbinRow.ID.String(), &service.InspectBobbinRequest{
		Grade:       "C",
		IsQualified: &notQualified,
	}); err != nil {
		t.Fatalf("inspect: %v", err)
	}

	got, err := client.BobbinGrade.Query().
		Where(bobbingrade.BobbinIDEQ(bobbinRow.ID)).
		Only(ctx)
	if err != nil {
		t.Fatalf("query grade: %v", err)
	}
	if got.IsQualified == nil {
		t.Fatal("IsQualified = NULL, want 非 nil（入参未透传，现场陈述被丢弃）")
	}
	if *got.IsQualified {
		t.Error("IsQualified = true, want false（入参未透传，落成了相反结论）")
	}
}

// 不存在的丝锭 UUID 必须映射成 40001（业务入参错误），而不是冒成 500。
//
// UpdateBobbinStatus / MarkBobbinPrinted 此前直接用 UpdateOneID(...).Exec()，
// ent 的 "not found" 错误没有任何判别类型，冒到 HTTP 层就是 500 —— 告诉运维
// 「同步服务坏了」，而事实只是「id 写错了」。同一文件里的 WeighBobbin /
// InspectBobbin 早已按 40001 处理；Task 9 新暴露的
// PUT /v1/bobbins/:id/status 与 POST /v1/bobbins/:id/print 必须与它们一致。
func TestBobbinWrite_NonexistentIDMapsTo40001(t *testing.T) {
	ctx := context.Background()
	missing := uuid.New().String()

	cases := []struct {
		name string
		call func(t *testing.T, svc *service.BobbinService) error
	}{
		{
			name: "UpdateBobbinStatus",
			call: func(t *testing.T, svc *service.BobbinService) error {
				t.Helper()
				return svc.UpdateBobbinStatus(ctx, missing, "completed")
			},
		},
		{
			name: "MarkBobbinPrinted",
			call: func(t *testing.T, svc *service.BobbinService) error {
				t.Helper()
				return svc.MarkBobbinPrinted(ctx, missing)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t)
			svc := service.NewBobbinService(client)

			err := tc.call(t, svc)
			if err == nil {
				t.Fatal("不存在的丝锭应返回错误")
			}
			if code := serviceErrorCode(t, err); code != 40001 {
				t.Errorf("ServiceError.Code = %d, want 40001（丝锭不存在；500 会让运维以为同步服务故障）", code)
			}
		})
	}
}

// 未知的 status 枚举值必须映射成 10001，与路由的 @Failure 400 承诺一致。
//
// 生成代码在 save 前才跑 bobbin.StatusValidator，其错误没有可判别的类型，
// 从前会冒成 500。
func TestUpdateBobbinStatus_InvalidStatusMapsTo10001(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)

	lotRow, err := client.Lot.Create().
		SetLotNumber("LOT-STATUS-BAD").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("create lot: %v", err)
	}
	bobbinRow, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-STATUS-BAD").
		SetLotID(lotRow.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx)
	if err != nil {
		t.Fatalf("create bobbin: %v", err)
	}

	err = svc.UpdateBobbinStatus(ctx, bobbinRow.ID.String(), "not-a-status")
	if err == nil {
		t.Fatal("非法 status 应返回错误")
	}
	if code := serviceErrorCode(t, err); code != 10001 {
		t.Errorf("ServiceError.Code = %d, want 10001（未知枚举值属于入参错误）", code)
	}
}

// serviceErrorCode 取出 *service.ServiceError 的 Code；非该类型时返回 0。
func serviceErrorCode(t *testing.T, err error) int {
	t.Helper()
	var svcErr *service.ServiceError
	if !errors.As(err, &svcErr) {
		t.Fatalf("错误类型 = %T (%v), want *service.ServiceError", err, err)
	}
	return svcErr.Code
}

// 五项等级分、综合分、质检项明细必须落到 bobbin_grade 上。
//
// 这三列此前在 schema 里存在但全仓库无人写入，导致报表的「五维度合格率」
// 「平均分」无数据源（报表 spec §6 缺口 A）。本用例钉住「写入并落库」。
func TestInspectBobbin_PersistsScoresAndDetails(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)
	bobbinRow := seedInspectBobbin(t, client, "BOBBIN-SCORE-1")

	sorting, weight, final, vision, knitting := 92.0, 88.0, 90.0, 85.0, 80.0
	finalScore := 87.5

	if err := svc.InspectBobbin(ctx, bobbinRow.ID.String(), &service.InspectBobbinRequest{
		Grade:      "A",
		Scores:     &service.InspectionScores{Sorting: &sorting, Weight: &weight, Final: &final, Vision: &vision, Knitting: &knitting},
		FinalScore: &finalScore,
		InspectionDetails: map[string]string{
			"appearance":   "pass",
			"weight_check": "pass",
			"broken_ends":  "fail",
		},
	}); err != nil {
		t.Fatalf("inspect: %v", err)
	}

	got, err := client.BobbinGrade.Query().
		Where(bobbingrade.BobbinIDEQ(bobbinRow.ID)).
		Only(ctx)
	if err != nil {
		t.Fatalf("query grade: %v", err)
	}

	if len(got.Scores) != 5 {
		t.Fatalf("scores 项数 = %d, want 5: %+v", len(got.Scores), got.Scores)
	}
	// JSON 往返后数字是 float64；逐项比对键名与值。
	wantScores := map[string]float64{
		"sorting": 92, "weight": 88, "final": 90, "vision": 85, "knitting": 80,
	}
	for k, want := range wantScores {
		v, ok := got.Scores[k].(float64)
		if !ok {
			t.Errorf("scores[%q] 缺失或类型错误: %v", k, got.Scores[k])
			continue
		}
		if v != want {
			t.Errorf("scores[%q] = %v, want %v", k, v, want)
		}
	}

	if got.FinalScore != 87.5 {
		t.Errorf("final_score = %v, want 87.5", got.FinalScore)
	}

	if len(got.InspectionDetails) != 3 {
		t.Fatalf("inspection_details 项数 = %d, want 3: %+v", len(got.InspectionDetails), got.InspectionDetails)
	}
	if v := got.InspectionDetails["broken_ends"]; v != "fail" {
		t.Errorf("inspection_details[broken_ends] = %v, want fail", v)
	}
}

// 未提供评分时三列必须保持 NULL，而不是落成空对象或 0 分。
//
// 「未录入」与「录入了 0 分」在报表里是两种完全不同的样本：
// 前者应从分母剔除，后者是真实的不合格。
func TestInspectBobbin_LeavesScoresNullWhenOmitted(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)
	bobbinRow := seedInspectBobbin(t, client, "BOBBIN-SCORE-NULL")

	if err := svc.InspectBobbin(ctx, bobbinRow.ID.String(), &service.InspectBobbinRequest{Grade: "B"}); err != nil {
		t.Fatalf("inspect: %v", err)
	}

	got, err := client.BobbinGrade.Query().
		Where(bobbingrade.BobbinIDEQ(bobbinRow.ID)).
		Only(ctx)
	if err != nil {
		t.Fatalf("query grade: %v", err)
	}
	if len(got.Scores) != 0 {
		t.Errorf("scores = %+v, want 空（未录入应保持 NULL）", got.Scores)
	}
	if len(got.InspectionDetails) != 0 {
		t.Errorf("inspection_details = %+v, want 空", got.InspectionDetails)
	}
	if got.FinalScore != 0 {
		t.Errorf("final_score = %v, want 0（NULL）", got.FinalScore)
	}
}

// 五项分必须齐全：缺一项的分数集无法算「五维度合格率」，
// 而缺项会被当成 0 分。
func TestInspectBobbin_RejectsIncompleteScores(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)
	bobbinRow := seedInspectBobbin(t, client, "BOBBIN-SCORE-INCOMPLETE")

	sorting, weight := 90.0, 88.0
	err := svc.InspectBobbin(ctx, bobbinRow.ID.String(), &service.InspectBobbinRequest{
		Grade:  "A",
		Scores: &service.InspectionScores{Sorting: &sorting, Weight: &weight},
	})
	svcErr, ok := err.(*service.ServiceError)
	if !ok {
		t.Fatalf("缺项应返回 ServiceError, got %T: %v", err, err)
	}
	if svcErr.Code != 10001 {
		t.Errorf("error code = %d, want 10001", svcErr.Code)
	}

	// 校验失败不得留下半条记录，也不得改动丝饼等级。
	if n, _ := client.BobbinGrade.Query().Where(bobbingrade.BobbinIDEQ(bobbinRow.ID)).Count(ctx); n != 0 {
		t.Errorf("校验失败仍写入了 %d 条质检记录", n)
	}
	row, err := client.Bobbin.Get(ctx, bobbinRow.ID)
	if err != nil {
		t.Fatalf("reload bobbin: %v", err)
	}
	if row.Grade != "" {
		t.Errorf("bobbin.grade = %q, want 空（校验失败不得改等级）", row.Grade)
	}
}

// 质检项取值限定为 pass/fail/na：自由文本会让「合格 / OK / 通过」
// 在报表里变成三个不同的分组。
func TestInspectBobbin_RejectsUnknownVerdict(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)
	bobbinRow := seedInspectBobbin(t, client, "BOBBIN-VERDICT")

	err := svc.InspectBobbin(ctx, bobbinRow.ID.String(), &service.InspectBobbinRequest{
		Grade:             "A",
		InspectionDetails: map[string]string{"appearance": "合格"},
	})
	svcErr, ok := err.(*service.ServiceError)
	if !ok {
		t.Fatalf("非法取值应返回 ServiceError, got %T: %v", err, err)
	}
	if svcErr.Code != 10001 {
		t.Errorf("error code = %d, want 10001", svcErr.Code)
	}
}

// seedInspectBobbin 造一个可质检的丝饼。
func seedInspectBobbin(t *testing.T, client *ent.Client, number string) *ent.Bobbin {
	t.Helper()
	ctx := context.Background()

	lotRow, err := client.Lot.Create().
		SetLotNumber("LOT-" + number).
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("create lot: %v", err)
	}

	bobbinRow, err := client.Bobbin.Create().
		SetBobbinNumber(number).
		SetLotID(lotRow.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx)
	if err != nil {
		t.Fatalf("create bobbin: %v", err)
	}

	return bobbinRow
}

// bobbinContainerFixture 是「同批次、不同容器」的丝饼样本：
//
//	palletA: BOBBIN-P-A1(completed)、BOBBIN-P-A2(producing)
//	palletB: BOBBIN-P-B1(completed)
//	barrelA: BOBBIN-R-1(producing)
//	cartonA: BOBBIN-C-1(completed)
//	无容器:  BOBBIN-N-1(producing)
//
// 每个容器都有唯一可命中的成员，且总有丝饼落在容器外：若过滤谓词写错
// （例如漏掉 WHERE），「未装箱的也一起返回」会让总数对不上。
type bobbinContainerFixture struct {
	lotID    uuid.UUID
	palletA  uuid.UUID
	palletB  uuid.UUID
	barrelID uuid.UUID
	cartonID uuid.UUID
}

func seedBobbinsInContainers(t *testing.T, client *ent.Client) bobbinContainerFixture {
	t.Helper()
	ctx := context.Background()

	lotRow, err := client.Lot.Create().
		SetLotNumber("LOT-CONTAINER-FILTER").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(100).
		Save(ctx)
	if err != nil {
		t.Fatalf("create lot: %v", err)
	}

	palletA, err := client.Pallet.Create().
		SetPalletCode("PLT-FILTER-A").
		SetLotID(lotRow.ID).
		Save(ctx)
	if err != nil {
		t.Fatalf("create pallet A: %v", err)
	}
	palletB, err := client.Pallet.Create().
		SetPalletCode("PLT-FILTER-B").
		SetLotID(lotRow.ID).
		Save(ctx)
	if err != nil {
		t.Fatalf("create pallet B: %v", err)
	}
	barrelRow, err := client.Barrel.Create().
		SetBarrelNumber("BRL-FILTER-1").
		SetLotID(lotRow.ID).
		Save(ctx)
	if err != nil {
		t.Fatalf("create barrel: %v", err)
	}
	cartonRow, err := client.Carton.Create().
		SetCartonNumber("CTN-FILTER-1").
		SetLotID(lotRow.ID).
		Save(ctx)
	if err != nil {
		t.Fatalf("create carton: %v", err)
	}

	// 每枚丝饼用独立的纺丝位号与编号，避免唯一约束与 Positive 校验干扰。
	seeds := []struct {
		number string
		pos    int
		status string
		pallet uuid.UUID
		barrel uuid.UUID
		carton uuid.UUID
	}{
		{"BOBBIN-P-A1", 1, "completed", palletA.ID, uuid.Nil, uuid.Nil},
		{"BOBBIN-P-A2", 2, "producing", palletA.ID, uuid.Nil, uuid.Nil},
		{"BOBBIN-P-B1", 3, "completed", palletB.ID, uuid.Nil, uuid.Nil},
		{"BOBBIN-R-1", 4, "producing", uuid.Nil, barrelRow.ID, uuid.Nil},
		{"BOBBIN-C-1", 5, "completed", uuid.Nil, uuid.Nil, cartonRow.ID},
		{"BOBBIN-N-1", 6, "producing", uuid.Nil, uuid.Nil, uuid.Nil},
	}
	for _, s := range seeds {
		builder := client.Bobbin.Create().
			SetBobbinNumber(s.number).
			SetLotID(lotRow.ID).
			SetSpinningPosition(s.pos).
			SetGrossWeight(1.5).
			SetNetWeight(1.2).
			SetStatus(bobbinStatus(s.status))
		// uuid.Nil 表示「未装该容器」：不能调用 SetPalletID(uuid.Nil)，
		// 否则会写入全零 UUID 而不是 NULL，等于伪造了一个「全零托盘」成员。
		if s.pallet != uuid.Nil {
			builder.SetPalletID(s.pallet)
		}
		if s.barrel != uuid.Nil {
			builder.SetBarrelID(s.barrel)
		}
		if s.carton != uuid.Nil {
			builder.SetCartonID(s.carton)
		}
		if _, err := builder.Save(ctx); err != nil {
			t.Fatalf("create bobbin %s: %v", s.number, err)
		}
	}

	return bobbinContainerFixture{
		lotID:    lotRow.ID,
		palletA:  palletA.ID,
		palletB:  palletB.ID,
		barrelID: barrelRow.ID,
		cartonID: cartonRow.ID,
	}
}

// bobbinStatus 把字符串转成 ent 的枚举值，省去在每个测试里重复导入。
func bobbinStatus(s string) bobbin.Status {
	return bobbin.Status(s)
}

// 按容器过滤必须只返回该容器内的丝饼，且 pagination.total 等于容器内枚数。
//
// 交付说明 §3.1 与 §六要求 GET /v1/bobbins 支持 barrel_id / carton_id / pallet_id；
// 此前只认 lot_id / status，前端只能按批次取回后自行筛。
func TestListBobbins_FiltersByContainer(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)
	f := seedBobbinsInContainers(t, client)

	cases := []struct {
		name   string
		filter service.BobbinListFilter
		want   []string
	}{
		{"pallet_id", service.BobbinListFilter{PalletID: f.palletA.String()}, []string{"BOBBIN-P-A1", "BOBBIN-P-A2"}},
		{"barrel_id", service.BobbinListFilter{BarrelID: f.barrelID.String()}, []string{"BOBBIN-R-1"}},
		{"carton_id", service.BobbinListFilter{CartonID: f.cartonID.String()}, []string{"BOBBIN-C-1"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list, total, err := svc.ListBobbins(ctx, 1, 100, tc.filter)
			if err != nil {
				t.Fatalf("ListBobbins: %v", err)
			}
			if total != len(tc.want) {
				t.Errorf("total = %d, want %d（total 必须是过滤后的枚数）", total, len(tc.want))
			}
			got := make(map[string]struct{}, len(list))
			for _, b := range list {
				got[b.BobbinNumber] = struct{}{}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("返回 %d 枚, want %d；实际=%v", len(got), len(tc.want), keysOf(got))
			}
			for _, want := range tc.want {
				if _, ok := got[want]; !ok {
					t.Errorf("缺少 %s；实际=%v", want, keysOf(got))
				}
			}
		})
	}
}

// 容器过滤与 status 组合必须同时生效（AND），不能一个覆盖另一个。
func TestListBobbins_ContainerFilterCombinesWithStatus(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)
	f := seedBobbinsInContainers(t, client)

	list, total, err := svc.ListBobbins(ctx, 1, 100, service.BobbinListFilter{
		PalletID: f.palletA.String(),
		Status:   "completed",
	})
	if err != nil {
		t.Fatalf("ListBobbins: %v", err)
	}
	if total != 1 {
		t.Errorf("total = %d, want 1（palletA 内只有 1 枚 completed）", total)
	}
	if len(list) != 1 || list[0].BobbinNumber != "BOBBIN-P-A1" {
		got := make([]string, 0, len(list))
		for _, b := range list {
			got = append(got, b.BobbinNumber)
		}
		t.Errorf("返回 = %v, want [BOBBIN-P-A1]", got)
	}
	if list[0].PalletID == nil || *list[0].PalletID != f.palletA.String() {
		t.Errorf("pallet_id = %v, want %s（响应必须带出所属托盘）", list[0].PalletID, f.palletA)
	}
}

// 回归：不带任何新参数时，结果与改动前一致 —— 全量、无隐式过滤。
func TestListBobbins_NoFilterReturnsAll(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)
	seedBobbinsInContainers(t, client)

	list, total, err := svc.ListBobbins(ctx, 1, 100, service.BobbinListFilter{})
	if err != nil {
		t.Fatalf("ListBobbins: %v", err)
	}
	if total != 6 {
		t.Errorf("total = %d, want 6（无过滤应返回全部，包含未装容器的）", total)
	}
	if len(list) != 6 {
		t.Errorf("返回 %d 枚, want 6", len(list))
	}
}

// 非法 UUID 不得静默退化为「不加过滤」。
//
// 旧实现对非法 lot_id 直接忽略解析错误，?lot_id=垃圾 会返回全量 ——
// 前端把它当成「该批次 0 枚」还是「全厂丝饼」全凭巧合。四个 UUID 过滤参数
// 统一返回 10001（入参错误），由 handler 映射为 400。
func TestListBobbins_RejectsMalformedUUIDFilters(t *testing.T) {
	client := newTestClient(t)
	ctx := context.Background()
	svc := service.NewBobbinService(client)

	cases := []struct {
		name   string
		filter service.BobbinListFilter
	}{
		{"lot_id", service.BobbinListFilter{LotID: "not-a-uuid"}},
		{"pallet_id", service.BobbinListFilter{PalletID: "not-a-uuid"}},
		{"barrel_id", service.BobbinListFilter{BarrelID: "not-a-uuid"}},
		{"carton_id", service.BobbinListFilter{CartonID: "not-a-uuid"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list, total, err := svc.ListBobbins(ctx, 1, 100, tc.filter)
			if err == nil {
				t.Fatalf("非法 %s 应报错，实际返回 %d 枚（total=%d）—— 静默退化为全量", tc.name, len(list), total)
			}
			if code := serviceErrorCode(t, err); code != 10001 {
				t.Errorf("error code = %d, want 10001", code)
			}
		})
	}
}

// keysOf 把集合键排序后返回，仅用于失败信息。
func keysOf(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
