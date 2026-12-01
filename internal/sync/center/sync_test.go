package center_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbin"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
	"github.com/yourusername/igh-silkroad/internal/sync/center"
	"github.com/yourusername/igh-silkroad/internal/sync/models"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"
)

func setupTestClient(t *testing.T) *ent.Client {
	// 使用内存SQLite，每个测试独立数据库名，避免相互污染且不触碰开发库
	db, err := sql.Open("sqlite", "file:synccentertest?mode=memory&cache=shared&_fk=1")
	if err != nil {
		t.Fatalf("failed opening sqlite: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		t.Fatalf("failed enabling foreign keys: %v", err)
	}

	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() { client.Close() })

	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("failed creating schema: %v", err)
	}

	return client
}

func TestUploadHandler_HandleUpload(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	ctx := context.Background()

	handler := center.NewUploadHandler(client)

	// 构造上传请求。
	//
	// EdgeID 必须是**已注册设备行的 UUID**，不是 edge_code：HandleUpload 用它
	// 作为 lot.edge_id 的外键，且解析失败会让整批被拒（此前是静默退化为
	// uuid.Nil 并照常写入 edge_id = NULL，与身份被伪造无法区分）。
	// 用真实设备行，顺带验证 edge_id 被真正写上而不是 NULL。
	edgeRow, err := client.Edge.Create().
		SetEdgeCode("edge-upload-test").
		SetEdgeName("上传测试设备").
		SetIPAddress("192.168.9.9").
		Save(ctx)
	if err != nil {
		t.Fatalf("failed creating edge row: %v", err)
	}

	lotID := uuid.New()
	req := &models.UploadRequest{
		EdgeID: edgeRow.ID.String(),
		Entries: []models.UploadEntry{
			{
				Table:     "lots",
				Operation: "create",
				ID:        lotID,
				Data: map[string]interface{}{
					"id":               lotID.String(),
					"lot_number":       "LOT-UPLOAD-001",
					"plc_lot_number":   "PLC-UPLOAD-001",
					"product_type":     "FDY",
					"product_spec":     "150D/48F",
					"planned_quantity": 100,
					"actual_quantity":  0,
					"status":           "in_progress",
				},
			},
		},
	}

	// 处理上传
	resp, err := handler.HandleUpload(ctx, req)
	if err != nil {
		t.Fatalf("HandleUpload failed: %v", err)
	}

	if resp.Applied != 1 {
		t.Errorf("Expected applied=1, got %d", resp.Applied)
	}

	if resp.Rejected != 0 {
		t.Errorf("Expected rejected=0, got %d (errors: %v)", resp.Rejected, resp.Errors)
	}

	// 验证数据已插入
	got, err := client.Lot.Get(ctx, lotID)
	if err != nil {
		t.Fatalf("Failed to retrieve created lot: %v", err)
	}

	if got.LotNumber != "LOT-UPLOAD-001" {
		t.Errorf("Expected lot_number=LOT-UPLOAD-001, got %s", got.LotNumber)
	}

	// 权威身份必须真正落到 edge_id 上，而不是 NULL
	if got.EdgeID != edgeRow.ID {
		t.Errorf("lot.edge_id = %v, want %v（权威设备 UUID）", got.EdgeID, edgeRow.ID)
	}

	t.Logf("✅ Upload test passed: created lot %s", got.LotNumber)
}

// 非 UUID 的 EdgeID 必须让整批被拒，而不是静默写入 edge_id = NULL。
//
// 此前 handleUpload 在 Parse 失败时退化为 uuid.Nil 并继续处理，返回 applied: N，
// 记录虽写入了却无法归属到任何设备 —— 与「身份被伪造」在观测上完全一致。
func TestUploadHandler_RejectsNonUUIDEdgeID(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	ctx := context.Background()
	handler := center.NewUploadHandler(client)

	lotID := uuid.New()
	req := &models.UploadRequest{
		EdgeID: "edge-001", // edge_code，不是设备行 UUID
		Entries: []models.UploadEntry{
			{
				Table:     "lots",
				Operation: "create",
				ID:        lotID,
				Data: map[string]interface{}{
					"id":               lotID.String(),
					"lot_number":       "LOT-BAD-EDGE",
					"product_type":     "FDY",
					"planned_quantity": 1,
					"status":           "in_progress",
				},
			},
		},
	}

	if _, err := handler.HandleUpload(ctx, req); err == nil {
		t.Fatal("非 UUID 的 EdgeID 应当返回错误")
	}

	// 整批拒绝意味着一条都不应落库
	if exists, err := client.Lot.Query().Where(lot.IDEQ(lotID)).Exist(ctx); err != nil {
		t.Fatalf("failed querying lot: %v", err)
	} else if exists {
		t.Error("EdgeID 非法时记录仍被写入")
	}
}

// 全零 UUID 也必须被拒 —— 它「能解析」，但不是有效身份。
//
// uuid.Parse("00000000-0000-0000-0000-000000000000") 返回 err == nil 且值为
// uuid.Nil，因此只检查解析错误拦不住它。放行后会命中 createLot 里的
// `if edgeID != uuid.Nil`，跳过 SetEdgeID，仍然写出 edge_id = NULL 并返回
// applied: N —— 与伪造身份在观测上无法区分。这是非 UUID 用例的另一半。
func TestUploadHandler_RejectsNilUUIDEdgeID(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	ctx := context.Background()
	handler := center.NewUploadHandler(client)

	lotID := uuid.New()
	req := &models.UploadRequest{
		EdgeID: uuid.Nil.String(), // 全零，可被 Parse 接受
		Entries: []models.UploadEntry{
			{
				Table:     "lots",
				Operation: "create",
				ID:        lotID,
				Data: map[string]interface{}{
					"id":               lotID.String(),
					"lot_number":       "LOT-NIL-EDGE",
					"product_type":     "FDY",
					"planned_quantity": 1,
					"status":           "in_progress",
				},
			},
		},
	}

	if _, err := handler.HandleUpload(ctx, req); err == nil {
		t.Fatal("全零 UUID 的 EdgeID 应当返回错误")
	}

	if exists, err := client.Lot.Query().Where(lot.IDEQ(lotID)).Exist(ctx); err != nil {
		t.Fatalf("failed querying lot: %v", err)
	} else if exists {
		t.Error("EdgeID 为空 UUID 时记录仍被写入（edge_id 会是 NULL）")
	}
}

func TestBaseDataProvider_HandlePullRequest(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	ctx := context.Background()

	// 创建测试数据
	_, err := client.SpinningLine.Create().
		SetLineNumber("L001").
		SetLineName("Line 1").
		SetCapacity(48).
		SetStatus("running").
		Save(ctx)

	if err != nil {
		t.Fatalf("failed creating test spinning line: %v", err)
	}

	provider := center.NewBaseDataProvider(client)

	// 构造拉取请求
	req := &models.BaseDataPullRequest{
		EdgeID: "edge-001",
		Tables: []string{"spinning_lines"},
	}

	// 处理拉取
	resp, err := provider.HandlePullRequest(ctx, req)
	if err != nil {
		t.Fatalf("HandlePullRequest failed: %v", err)
	}

	if len(resp.Data["spinning_lines"]) == 0 {
		t.Error("Expected spinning_lines data, got empty")
	}

	t.Logf("✅ Pull test passed: got %d spinning lines", len(resp.Data["spinning_lines"]))
}

// 边端账号与中心账号各自独立：base-data 不得下发 users，更不得泄露密码哈希。
//
// 这是协议级的回归锁：getTableData 对未知表返回 nil,nil，今天即使边端请求
// users 也拿不到数据；但将来若有人「顺手」把 users 加进 switch，本用例会立刻
// 变红。密码哈希一旦经网络落到每台边端 SQLite，凭证暴露面会成倍扩大。
func TestBaseDataProvider_UsersTableNeverLeaksPasswordHash(t *testing.T) {
	client := setupTestClient(t)
	ctx := context.Background()

	// 库里必须真的存在带哈希的用户，否则「没泄露」是空转
	if _, err := client.User.Create().
		SetUsername("admin-leakcheck").
		SetPasswordHash("240be518fabd2724ddb6f04eeb1da5967448d7e831c08c8fa822809f74c720a9").
		SetFullName("管理员").
		SetRole(user.RoleAdmin).
		SetIsActive(true).
		Save(ctx); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	provider := center.NewBaseDataProvider(client)
	resp, err := provider.HandlePullRequest(ctx, &models.BaseDataPullRequest{
		EdgeID: "edge-001",
		Tables: []string{"users"},
	})
	if err != nil {
		t.Fatalf("HandlePullRequest failed: %v", err)
	}

	if rows := resp.Data["users"]; len(rows) != 0 {
		t.Errorf("data.users 应为空，实际返回 %d 行", len(rows))
	}

	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	body := string(raw)
	if strings.Contains(body, "password_hash") {
		t.Errorf("base-data 响应出现 password_hash: %s", body)
	}
	if strings.Contains(body, "240be518fabd2724ddb6f04eeb1da5967448d7e831c08c8fa822809f74c720a9") {
		t.Errorf("base-data 响应泄露了密码哈希: %s", body)
	}
	if strings.Contains(body, "admin-leakcheck") {
		t.Errorf("base-data 响应泄露了用户名: %s", body)
	}
}

func TestSortEntriesByDependency(t *testing.T) {
	lotID := uuid.New()
	barrelID := uuid.New()
	bobbinID := uuid.New()

	// 故意乱序：bobbin 先于 barrel，barrel 先于 lot
	entries := []models.UploadEntry{
		{Table: "bobbins", Operation: "create", ID: bobbinID},
		{Table: "barrels", Operation: "create", ID: barrelID},
		{Table: "lots", Operation: "create", ID: lotID},
	}

	sorted := center.SortEntriesByDependency(entries)

	want := []string{"lots", "barrels", "bobbins"}
	for i, e := range sorted {
		if e.Table != want[i] {
			t.Errorf("位置 %d = %q, want %q（必须按依赖顺序）", i, e.Table, want[i])
		}
	}
}

func TestSortEntriesByDependency_StableForUnknownTables(t *testing.T) {
	entries := []models.UploadEntry{
		{Table: "unknown_b", Operation: "create", ID: uuid.New()},
		{Table: "lots", Operation: "create", ID: uuid.New()},
		{Table: "unknown_a", Operation: "create", ID: uuid.New()},
	}

	sorted := center.SortEntriesByDependency(entries)

	if sorted[0].Table != "lots" {
		t.Errorf("首个应为 lots，实际 %q", sorted[0].Table)
	}
	// 未知表保持相对顺序
	if sorted[1].Table != "unknown_b" || sorted[2].Table != "unknown_a" {
		t.Errorf("未知表相对顺序应保持，实际 %q, %q", sorted[1].Table, sorted[2].Table)
	}
}

// 载荷中的 edge_id 必须被忽略，使用请求级 EdgeID
// delete 必须子先父后，且与 create/update 混排时仍保持全序。
//
// 比较键是 (阶段, 依赖序)：非 delete 在前并升序（父先建），delete 在后并
// 降序（子先删）。若只在「两边都是 delete」时反转 rank，比较关系会随比较
// 对象变化而不满足传递性，sort.SliceStable 的结果将不确定。
func TestSortEntriesByDependency_DeletesChildrenFirst(t *testing.T) {
	entries := []models.UploadEntry{
		{Table: "lots", Operation: "delete", ID: uuid.New()},
		{Table: "bobbins", Operation: "delete", ID: uuid.New()},
		{Table: "bobbin_grades", Operation: "delete", ID: uuid.New()},
		{Table: "bobbins", Operation: "create", ID: uuid.New()},
		{Table: "lots", Operation: "create", ID: uuid.New()},
	}

	sorted := center.SortEntriesByDependency(entries)

	want := []struct{ table, op string }{
		{"lots", "create"},
		{"bobbins", "create"},
		{"bobbin_grades", "delete"}, // 未知表在 delete 阶段排最前
		{"bobbins", "delete"},
		{"lots", "delete"},
	}
	for i, w := range want {
		if sorted[i].Table != w.table || sorted[i].Operation != w.op {
			t.Errorf("位置 %d = %s/%s, want %s/%s",
				i, sorted[i].Operation, sorted[i].Table, w.op, w.table)
		}
	}
}

func TestCreateLot_IgnoresPayloadEdgeID(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	authoritativeEdge, err := client.Edge.Create().
		SetEdgeCode("edge-authoritative").
		SetEdgeName("权威设备").
		SetIPAddress("192.168.2.84").
		Save(ctx)
	if err != nil {
		t.Fatalf("failed creating edge: %v", err)
	}

	forgedEdge, err := client.Edge.Create().
		SetEdgeCode("edge-forged").
		SetEdgeName("伪造设备").
		SetIPAddress("10.0.0.1").
		Save(ctx)
	if err != nil {
		t.Fatalf("failed creating forged edge: %v", err)
	}

	handler := center.NewUploadHandler(client)

	lotID := uuid.New()
	req := &models.UploadRequest{
		EdgeID: authoritativeEdge.ID.String(), // Center 推导出的权威身份
		Entries: []models.UploadEntry{
			{
				Table:     "lots",
				Operation: "create",
				ID:        lotID,
				Data: map[string]interface{}{
					"id":               lotID.String(),
					"lot_number":       "LOT-FORGERY-001",
					"edge_id":          forgedEdge.ID.String(), // 载荷试图伪造
					"product_type":     "FDY",
					"planned_quantity": 100,
					"actual_quantity":  0,
					"status":           "in_progress",
				},
			},
		},
	}

	resp, err := handler.HandleUpload(ctx, req)
	if err != nil {
		t.Fatalf("HandleUpload failed: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Lot.Get(ctx, lotID)
	if err != nil {
		t.Fatalf("failed retrieving lot: %v", err)
	}

	if got.EdgeID != authoritativeEdge.ID {
		t.Errorf("EdgeID = %v, want %v（必须用权威身份，忽略载荷）",
			got.EdgeID, authoritativeEdge.ID)
	}
	if got.EdgeID == forgedEdge.ID {
		t.Error("载荷中的 edge_id 被采信了 —— 这是安全缺陷")
	}
}

// 载荷完全不含 edge_id 时，仍必须写入鉴权层推导的权威设备 UUID。
//
// 这是 Task 4 审查中暂缓的断言：与 TestCreateLot_IgnoresPayloadEdgeID
// 覆盖的「伪造」场景互补，本用例覆盖「缺失」场景 —— 载荷里根本没有
// edge_id，因此落库的值只可能来自 req.EdgeID。
func TestHandleEdgeUpload_StampsAuthoritativeEdgeUUID(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	authoritativeEdge, err := client.Edge.Create().
		SetEdgeCode("edge-absent-payload").
		SetEdgeName("权威设备-载荷缺失").
		SetIPAddress("192.168.2.85").
		Save(ctx)
	if err != nil {
		t.Fatalf("failed creating edge: %v", err)
	}

	handler := center.NewUploadHandler(client)

	lotID := uuid.New()
	data := map[string]interface{}{
		"id":               lotID.String(),
		"lot_number":       "LOT-ABSENT-EDGE-001",
		"product_type":     "FDY",
		"planned_quantity": 100,
		"actual_quantity":  0,
		"status":           "in_progress",
	}

	// 前提断言：载荷必须完全不含 edge_id，否则本用例无法证明
	// 身份来自 req.EdgeID 而非载荷。
	if _, present := data["edge_id"]; present {
		t.Fatal("测试构造错误：data 不得包含 edge_id")
	}

	req := &models.UploadRequest{
		EdgeID: authoritativeEdge.ID.String(), // 鉴权层推导的权威身份
		Entries: []models.UploadEntry{
			{
				Table:     "lots",
				Operation: "create",
				ID:        lotID,
				Data:      data,
			},
		},
	}

	resp, err := handler.HandleUpload(ctx, req)
	if err != nil {
		t.Fatalf("HandleUpload failed: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Lot.Get(ctx, lotID)
	if err != nil {
		t.Fatalf("failed retrieving lot: %v", err)
	}

	if got.EdgeID != authoritativeEdge.ID {
		t.Errorf("EdgeID = %v, want %v（载荷无 edge_id 时仍应落权威身份）",
			got.EdgeID, authoritativeEdge.ID)
	}
	if got.EdgeID == uuid.Nil {
		t.Error("EdgeID 为 uuid.Nil：权威身份未能落到外键上")
	}
}

// 上传批次内若丝锭（bobbins）先于其所属批次（lots）到达，HandleUpload 必须
// 先处理 lots，否则 bobbin 的 lot_id 外键指向一条尚不存在的记录，插入被
// SQLite 外键约束拒绝。
//
// 这是 SortEntriesByDependency 唯一能被端到端观测到的接缝：排序只有在批次
// 含 >= 2 条记录时才可能改变行为，而 handler 目前只支持 lots/bobbins 两张表，
// 故 lots-before-bobbins 是排序当前唯一影响的顺序，也正是边端队列冲刷的
// 真实形态：先落纱出桶（bobbin），再补批次头（lot）。
//
// 若 handler.go 中 HandleUpload 的排序调用被移除，本用例必须失败：bobbin
// 插入会撞上真实外键（setupTestClient 以 _fk=1 打开连接并显式执行
// PRAGMA foreign_keys = ON），applied 退化为 1、rejected 变为 1。
func TestHandleUpload_SortsBobbinsAfterLots(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	authoritativeEdge, err := client.Edge.Create().
		SetEdgeCode("edge-sort-order").
		SetEdgeName("排序验证设备").
		SetIPAddress("192.168.2.86").
		Save(ctx)
	if err != nil {
		t.Fatalf("failed creating edge: %v", err)
	}

	handler := center.NewUploadHandler(client)

	lotID := uuid.New()
	bobbinID := uuid.New()

	// 刻意乱序：bobbin 先于其所属 lot 到达
	req := &models.UploadRequest{
		EdgeID: authoritativeEdge.ID.String(),
		Entries: []models.UploadEntry{
			{
				Table:     "bobbins",
				Operation: "create",
				ID:        bobbinID,
				Data: map[string]interface{}{
					"id":                bobbinID.String(),
					"bobbin_number":     "BOBBIN-ORDER-001",
					"lot_id":            lotID.String(),
					"lot_number":        "LOT-ORDER-001", // 父行解析依据（本任务起 lot_id 不再被采信）
					"spinning_position": 1,
					"gross_weight":      5.2,
					"net_weight":        4.8,
					"status":            "producing",
				},
			},
			{
				Table:     "lots",
				Operation: "create",
				ID:        lotID,
				Data: map[string]interface{}{
					"id":               lotID.String(),
					"lot_number":       "LOT-ORDER-001",
					"product_type":     "FDY",
					"planned_quantity": 100,
					"actual_quantity":  0,
					"status":           "in_progress",
				},
			},
		},
	}

	resp, err := handler.HandleUpload(ctx, req)
	if err != nil {
		t.Fatalf("HandleUpload failed: %v", err)
	}

	if resp.Applied != 2 {
		t.Errorf("applied = %d, want 2（未排序时 bobbin 先撞 lot_id 外键）; errors=%v",
			resp.Applied, resp.Errors)
	}
	if resp.Rejected != 0 {
		t.Errorf("rejected = %d, want 0; errors=%v", resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 0 {
		t.Errorf("Errors 应为空，实际 %v", resp.Errors)
	}

	// 顺带确认外键确实指向了正确的批次
	got, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("failed retrieving bobbin: %v", err)
	}
	if got.LotID != lotID {
		t.Errorf("bobbin.LotID = %v, want %v", got.LotID, lotID)
	}
}

// 重传同一批两次：Center 不得出现重复行，且字段应被更新
func TestUpsertLot_RepublishUpdatesInPlace(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	handler := center.NewUploadHandler(client)
	lotID := uuid.New()

	mk := func(status string) *models.UploadRequest {
		return &models.UploadRequest{
			EdgeID: edgeRowID(t, client).String(),
			Entries: []models.UploadEntry{{
				Table: "lots", Operation: "create", ID: lotID,
				Data: map[string]interface{}{
					"id": lotID.String(), "lot_number": "LOT-UPSERT-1",
					"product_type": "FDY", "planned_quantity": 10,
					"actual_quantity": 0, "status": status,
				},
			}},
		}
	}

	if _, err := handler.HandleUpload(ctx, mk("in_progress")); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	if _, err := handler.HandleUpload(ctx, mk("completed")); err != nil {
		t.Fatalf("second upload: %v", err)
	}

	n, err := client.Lot.Query().Where(lot.LotNumberEQ("LOT-UPSERT-1")).Count(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("行数 = %d, want 1（重传应更新而非新建）", n)
	}

	got, err := client.Lot.Get(ctx, lotID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(got.Status) != "completed" {
		t.Errorf("Status = %q, want %q（重传应更新字段）", got.Status, "completed")
	}
}

// Center 已存在同编号但不同 UUID 的行 → 应认领该行，不新建、不报错
func TestUpsertLot_ClaimsExistingByLotNumber(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	// Center 侧先存在一行（模拟人工/历史创建），ID 与 Edge 本地不同
	existing, err := client.Lot.Create().
		SetLotNumber("LOT-CLAIM-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	edgeLocalID := uuid.New() // Edge 本地是另一个 UUID
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "lots", Operation: "create", ID: edgeLocalID,
			Data: map[string]interface{}{
				"id": edgeLocalID.String(), "lot_number": "LOT-CLAIM-1",
				"product_type": "FDY", "planned_quantity": 20,
				"actual_quantity": 0, "status": "completed",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	n, err := client.Lot.Query().Where(lot.LotNumberEQ("LOT-CLAIM-1")).Count(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("行数 = %d, want 1（应认领既有行，不得新建重复）", n)
	}

	got, err := client.Lot.Get(ctx, existing.ID)
	if err != nil {
		t.Fatalf("get existing: %v", err)
	}
	if got.PlannedQuantity != 20 {
		t.Errorf("PlannedQuantity = %d, want 20（认领后应更新该行）", got.PlannedQuantity)
	}
}

// 重传同一丝饼两次：Center 不得出现重复行，且字段应被更新。
//
// 与 TestUpsertLot_RepublishUpdatesInPlace 同构，覆盖 upsertBobbin 的
// 「先按 ID 命中再更新」分支 —— Task 5 只测了 bobbin 的插入（解引用）路径，
// 该更新分支否则无测试。
//
// 载荷刻意同时带 lot_id（Center 行的真 ID）与 lot_number：Task 5 会把 lot_id
// 改为按 lot_number 解引用，带上 lot_number 后本用例在改写前后都成立。
func TestUpsertBobbin_RepublishUpdatesInPlace(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BOBBIN-UPSERT-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	handler := center.NewUploadHandler(client)
	bobbinID := uuid.New()

	mk := func(status string) *models.UploadRequest {
		return &models.UploadRequest{
			EdgeID: edgeRowID(t, client).String(),
			Entries: []models.UploadEntry{{
				Table: "bobbins", Operation: "create", ID: bobbinID,
				Data: map[string]interface{}{
					"id":                bobbinID.String(),
					"bobbin_number":     "BOBBIN-UPSERT-1",
					"lot_id":            centerLot.ID.String(),
					"lot_number":        "LOT-BOBBIN-UPSERT-1",
					"spinning_position": 1,
					"gross_weight":      5.2,
					"net_weight":        4.8,
					"status":            status,
				},
			}},
		}
	}

	if _, err := handler.HandleUpload(ctx, mk("producing")); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	if _, err := handler.HandleUpload(ctx, mk("completed")); err != nil {
		t.Fatalf("second upload: %v", err)
	}

	n, err := client.Bobbin.Query().Where(bobbin.BobbinNumberEQ("BOBBIN-UPSERT-1")).Count(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("行数 = %d, want 1（重传应更新而非新建）", n)
	}

	got, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(got.Status) != "completed" {
		t.Errorf("Status = %q, want %q（重传应更新字段）", got.Status, "completed")
	}
}

// 载荷**不含** grade/tare_weight 键时，重传不写入这两个字段，故 Center 既有的值保留。
//
// 精确契约：本用例只钉「键缺失 ⇒ 不写」（Task 3 的载荷省略未设字段 + Nillable
// setter 的 `if v != nil` no-op）。它**不**主张「重传永远不会抹掉既有值」——
// 若载荷显式带空值，行为另见 TestUpsertBobbin_EmptyGradeClearsStoredValue。
// 若有人把 Nillable setter 换成非 Nillable（空值即清空）或加上 Clear*，本用例必须失败。
func TestUpsertBobbin_AbsentGradeLeavesStoredValue(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BOBBIN-GRADE-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	handler := center.NewUploadHandler(client)
	bobbinID := uuid.New()

	withGrade := &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbins", Operation: "create", ID: bobbinID,
			Data: map[string]interface{}{
				"id":                bobbinID.String(),
				"bobbin_number":     "BOBBIN-GRADE-1",
				"lot_id":            centerLot.ID.String(),
				"lot_number":        "LOT-BOBBIN-GRADE-1",
				"spinning_position": 1,
				"gross_weight":      5.2,
				"net_weight":        4.8,
				"tare_weight":       0.4,
				"grade":             "A",
				"status":            "completed",
			},
		}},
	}

	// 第二次上传：载荷不含 grade/tare_weight（模拟 Task 3 省略未设字段）
	withoutGrade := &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbins", Operation: "create", ID: bobbinID,
			Data: map[string]interface{}{
				"id":                bobbinID.String(),
				"bobbin_number":     "BOBBIN-GRADE-1",
				"lot_id":            centerLot.ID.String(),
				"lot_number":        "LOT-BOBBIN-GRADE-1",
				"spinning_position": 1,
				"gross_weight":      5.2,
				"net_weight":        4.8,
				"status":            "completed",
			},
		}},
	}

	if _, err := handler.HandleUpload(ctx, withGrade); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	if _, err := handler.HandleUpload(ctx, withoutGrade); err != nil {
		t.Fatalf("second upload: %v", err)
	}

	got, err := client.Bobbin.Query().
		Where(bobbin.IDEQ(bobbinID)).
		Select(bobbin.FieldGrade, bobbin.FieldTareWeight).
		Only(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Grade != "A" {
		t.Errorf("Grade = %q, want \"A\"（载荷缺该键时应保留既有值）", got.Grade)
	}
	if got.TareWeight != 0.4 {
		t.Errorf("TareWeight = %v, want 0.4（载荷缺该键时应保留既有值）", got.TareWeight)
	}
}

// edgeRowID 创建（或复用）一条 Edge 行并返回其 ID。
// 上传路径要求 req.EdgeID 是设备行的 UUID。
func edgeRowID(t *testing.T, client *ent.Client) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if row, err := client.Edge.Query().First(ctx); err == nil {
		return row.ID
	}
	row, err := client.Edge.Create().
		SetEdgeCode("edge-upsert-test").
		SetEdgeName("测试设备").
		SetIPAddress("192.168.2.84").
		Save(ctx)
	if err != nil {
		t.Fatalf("create edge: %v", err)
	}
	return row.ID
}

// 认领既有行时不得覆盖其来源设备（edge_id 是历史事实，不是当前归属）。
//
// 场景：Center 已有一行 LOT-CLAIM-EDGE-1，来源为设备 A（cmd/seed 或人工插入
// 会 SetEdgeID）。设备 B 上线后上传同编号的批次 —— resolveLot 按 ID 未命中、
// 按编号命中并认领该行。若 updateLotRow 无条件写 SetEdgeID(edgeID)，
// edge_id 会被改写成 B，而 LotService.ListLots 与 Center 批次列表的
// ?edge_id= 过滤直接依赖它，运维按设备筛选批次即会看到 A 的记录挂在 B 名下。
func TestUpsertLot_ClaimKeepsExistingEdgeID(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	deviceA, err := client.Edge.Create().
		SetEdgeCode("edge-claim-origin").
		SetEdgeName("原产设备").
		SetIPAddress("192.168.2.90").
		Save(ctx)
	if err != nil {
		t.Fatalf("create device A: %v", err)
	}
	deviceB, err := client.Edge.Create().
		SetEdgeCode("edge-claim-newcomer").
		SetEdgeName("新上线设备").
		SetIPAddress("192.168.2.91").
		Save(ctx)
	if err != nil {
		t.Fatalf("create device B: %v", err)
	}

	// Center 侧既有行：同编号、来源设备 A、ID 与 Edge 本地不同
	existing, err := client.Lot.Create().
		SetLotNumber("LOT-CLAIM-EDGE-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		SetEdgeID(deviceA.ID).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	edgeLocalID := uuid.New()
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: deviceB.ID.String(), // 上传者是设备 B
		Entries: []models.UploadEntry{{
			Table: "lots", Operation: "create", ID: edgeLocalID,
			Data: map[string]interface{}{
				"id": edgeLocalID.String(), "lot_number": "LOT-CLAIM-EDGE-1",
				"product_type": "FDY", "planned_quantity": 20,
				"actual_quantity": 0, "status": "completed",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Lot.Get(ctx, existing.ID)
	if err != nil {
		t.Fatalf("get existing: %v", err)
	}
	if got.EdgeID != deviceA.ID {
		t.Errorf("EdgeID = %v, want %v（认领不得覆盖既有来源设备）", got.EdgeID, deviceA.ID)
	}
	if got.EdgeID == deviceB.ID {
		t.Error("EdgeID 被改写成上传者 B —— edge_id 是历史来源，不得覆盖")
	}
	// 认领本身仍须生效（字段被更新）
	if got.PlannedQuantity != 20 {
		t.Errorf("PlannedQuantity = %d, want 20（认领后应更新该行）", got.PlannedQuantity)
	}
}

// 认领的行若原本没有来源设备，应补上权威身份 —— 与上一个用例互补。
//
// 历史/人工创建的行（无 edge_id）在设备接管后应被归属到该设备，
// 但仅限「原本为空」的情形。
func TestUpsertLot_ClaimStampsNilEdgeID(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	// Center 侧既有行：同编号、**无** edge_id、ID 与 Edge 本地不同
	existing, err := client.Lot.Create().
		SetLotNumber("LOT-CLAIM-NOEDGE-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if existing.EdgeID != uuid.Nil {
		t.Fatalf("前提不成立：seed 行的 EdgeID 应为 uuid.Nil，实际 %v", existing.EdgeID)
	}

	device := edgeRowID(t, client)
	edgeLocalID := uuid.New()
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: device.String(),
		Entries: []models.UploadEntry{{
			Table: "lots", Operation: "create", ID: edgeLocalID,
			Data: map[string]interface{}{
				"id": edgeLocalID.String(), "lot_number": "LOT-CLAIM-NOEDGE-1",
				"product_type": "FDY", "planned_quantity": 20,
				"actual_quantity": 0, "status": "completed",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Lot.Get(ctx, existing.ID)
	if err != nil {
		t.Fatalf("get existing: %v", err)
	}
	if got.EdgeID != device {
		t.Errorf("EdgeID = %v, want %v（认领无来源的行时应补上权威身份）", got.EdgeID, device)
	}
}

// 丝饼按业务编号认领：Center 已有同编号但不同 UUID 的行 → 认领该行、不新建。
//
// 与 lot 侧的 TestUpsertLot_ClaimsExistingByLotNumber 同构，覆盖
// resolveBobbin 的按编号命中分支（handler.go 的 by-number 查询）——
// TestUpsertBobbin_RepublishUpdatesInPlace 复用同一个 ID，只走到 ID 命中。
func TestUpsertBobbin_ClaimsExistingByBobbinNumber(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BOBBIN-CLAIM-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	// Center 侧已有丝饼：同编号、不同 UUID、毛重 5.0
	existing, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-CLAIM-1").
		SetLotID(centerLot.ID).
		SetSpinningPosition(1).
		SetGrossWeight(5.0).
		SetNetWeight(4.6).
		SetStatus(bobbin.StatusProducing).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed bobbin: %v", err)
	}

	edgeLocalID := uuid.New() // Edge 本地是另一个 UUID
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbins", Operation: "create", ID: edgeLocalID,
			Data: map[string]interface{}{
				"id":                edgeLocalID.String(),
				"bobbin_number":     "BOBBIN-CLAIM-1",
				"lot_id":            centerLot.ID.String(),
				"lot_number":        "LOT-BOBBIN-CLAIM-1",
				"spinning_position": 1,
				"gross_weight":      5.5,
				"net_weight":        5.1,
				"status":            "completed",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	n, err := client.Bobbin.Query().Where(bobbin.BobbinNumberEQ("BOBBIN-CLAIM-1")).Count(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("行数 = %d, want 1（应认领既有行，不得新建重复）", n)
	}

	// 认领的是 Center 既有行（保留其 ID），且字段被更新
	got, err := client.Bobbin.Get(ctx, existing.ID)
	if err != nil {
		t.Fatalf("get existing: %v", err)
	}
	if got.GrossWeight != 5.5 {
		t.Errorf("GrossWeight = %v, want 5.5（认领后应更新该行）", got.GrossWeight)
	}
	// 未命中 Edge 本地 ID —— 证明走的是按编号认领而非按 ID
	if _, err := client.Bobbin.Get(ctx, edgeLocalID); err == nil {
		t.Error("以 Edge 本地 UUID 新建了行 —— 应按编号认领既有行")
	}
}

// 载荷**显式带** grade:""（键存在、值为空串）时，覆盖函数把它解析为
// 非 nil 的 *string("")，故 SetNillableGrade 会写入并清空既有值。
//
// 这是对 TestUpsertBobbin_AbsentGradeLeavesStoredValue 的补充：那个用例只钉
// 「键缺失 ⇒ 不写」；本用例钉「键存在且为空 ⇒ 视为清空」。二者共同界定
// Nillable setter 的实际语义，避免「重传不会抹掉既有值」被误解为无条件成立。
func TestUpsertBobbin_EmptyGradeClearsStoredValue(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BOBBIN-GRADE-CLEAR-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	handler := center.NewUploadHandler(client)
	bobbinID := uuid.New()

	mk := func(grade interface{}) *models.UploadRequest {
		data := map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-GRADE-CLEAR-1",
			"lot_id":            centerLot.ID.String(),
			"lot_number":        "LOT-BOBBIN-GRADE-CLEAR-1",
			"spinning_position": 1,
			"gross_weight":      5.2,
			"net_weight":        4.8,
			"status":            "completed",
		}
		if grade != nil {
			data["grade"] = grade
		}
		return &models.UploadRequest{
			EdgeID: edgeRowID(t, client).String(),
			Entries: []models.UploadEntry{{
				Table: "bobbins", Operation: "create", ID: bobbinID, Data: data,
			}},
		}
	}

	// 第一次：带 grade "A"
	if _, err := handler.HandleUpload(ctx, mk("A")); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	// 第二次：显式带空串（键存在、值为 ""）
	if _, err := handler.HandleUpload(ctx, mk("")); err != nil {
		t.Fatalf("second upload: %v", err)
	}

	got, err := client.Bobbin.Query().
		Where(bobbin.IDEQ(bobbinID)).
		Select(bobbin.FieldGrade).
		Only(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Grade != "" {
		t.Errorf("Grade = %q, want \"\"（载荷显式传空串应清空既有值）", got.Grade)
	}
}

// 载荷里的 lot_id 是 Edge 本地 UUID，Center 必须按 lot_number 解引用，
// 把子记录挂到 Center 自己的批次行上。
func TestUploadBobbin_DereferencesParentByLotNumber(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	// Center 侧已有的批次（UUID 与 Edge 本地不同）
	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-DEREF-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	edgeLocalLotID := uuid.New() // Edge 本地的批次 UUID，Center 不认识
	bobbinID := uuid.New()

	handler := center.NewUploadHandler(client)
	upload := func() *models.UploadResponse {
		resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
			EdgeID: edgeRowID(t, client).String(),
			Entries: []models.UploadEntry{{
				Table: "bobbins", Operation: "create", ID: bobbinID,
				Data: map[string]interface{}{
					"id":                bobbinID.String(),
					"bobbin_number":     "BOBBIN-DEREF-1",
					"lot_id":            edgeLocalLotID.String(), // 陷阱：会被忽略
					"lot_number":        "LOT-DEREF-1",           // 真依据
					"spinning_position": 1,
					"gross_weight":      1.5,
					"net_weight":        1.2,
					"status":            "producing",
				},
			}},
		})
		if err != nil {
			t.Fatalf("HandleUpload: %v", err)
		}
		return resp
	}

	resp := upload()
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("get bobbin: %v", err)
	}
	if got.LotID != centerLot.ID {
		t.Errorf("LotID = %v, want %v（必须按编号解引用到 Center 的批次，而非采信载荷的 lot_id）",
			got.LotID, centerLot.ID)
	}
	if got.LotID == edgeLocalLotID {
		t.Error("采信了载荷中的 lot_id —— 这是安全缺陷")
	}

	// 第二遍：同一载荷重传。此时 Center 已存在该 bobbin_number 的行，
	// upsertBobbin 走认领路径转 updateBobbinRow —— 该路径也必须按编号解引用，
	// 否则会把子记录挂回不存在的 edgeLocalLotID（外键失败）或挂错父行。
	resp2 := upload()
	if resp2.Applied != 1 {
		t.Fatalf("second pass applied = %d, want 1; errors=%v", resp2.Applied, resp2.Errors)
	}
	got2, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("get bobbin after second pass: %v", err)
	}
	if got2.LotID != centerLot.ID {
		t.Errorf("第二遍后 LotID = %v, want %v（认领路径 updateBobbinRow 也必须按编号解引用）",
			got2.LotID, centerLot.ID)
	}
}

// 落纱上传：按 lot_number 挂到 Center 的批次，且状态与重量落库
func TestUpsertDoffing_PersistsWithDereferencedLot(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-DOFF-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	lineID := uuid.New()
	doffingID := uuid.New()
	operatorID := uuid.New()
	handler := center.NewUploadHandler(client)

	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "doffings", Operation: "create", ID: doffingID,
			Data: map[string]interface{}{
				"id":                doffingID.String(),
				"lot_id":            uuid.New().String(), // 陷阱：忽略
				"lot_number":        "LOT-DOFF-1",
				"spinning_line_id":  lineID.String(),
				"spinning_position": 3,
				"bobbin_number":     "BOBBIN-DOFF-1",
				"actual_weight":     1.75,
				"grade":             "B",
				"operator_id":       operatorID.String(),
				"status":            "confirmed",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Doffing.Get(ctx, doffingID)
	if err != nil {
		t.Fatalf("get doffing: %v", err)
	}
	if got.LotID != centerLot.ID {
		t.Errorf("LotID = %v, want %v", got.LotID, centerLot.ID)
	}
	if string(got.Status) != "confirmed" {
		t.Errorf("Status = %q, want %q", got.Status, "confirmed")
	}
	if got.ActualWeight != 1.75 {
		t.Errorf("ActualWeight = %v, want 1.75", got.ActualWeight)
	}
	if got.Grade != "B" {
		t.Errorf("Grade = %q, want %q", got.Grade, "B")
	}
	// 操作员归属：doffings 无 operator 外键，Center 直接落 UUID
	if got.OperatorID != operatorID {
		t.Errorf("OperatorID = %v, want %v（载荷带该键时应落库，而非留零值）", got.OperatorID, operatorID)
	}
}

// operator_id 键缺席时留 uuid.Nil，不得被顶替成某个值。
//
// operator_id 是 Optional 列（可空）。Edge 的采集器只在非 nil 时才发该键，
// 故缺席是常态（落纱创建时未指定操作员）。Center 若给它一个非零兜底值，
// 会把「不知道谁操作的」写成「某人操作的」—— 只增不改的历史表，无法纠正。
func TestUpsertDoffing_AbsentOperatorIDStaysNil(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-DOFF-NOOP").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	doffingID := uuid.New()
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "doffings", Operation: "create", ID: doffingID,
			Data: map[string]interface{}{
				"id":                doffingID.String(),
				"lot_number":        "LOT-DOFF-NOOP",
				"spinning_line_id":  uuid.New().String(),
				"spinning_position": 1,
				"status":            "pending",
				// operator_id 故意缺席
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Doffing.Get(ctx, doffingID)
	if err != nil {
		t.Fatalf("get doffing: %v", err)
	}
	if got.LotID != centerLot.ID {
		t.Errorf("LotID = %v, want %v", got.LotID, centerLot.ID)
	}
	if got.OperatorID != uuid.Nil {
		t.Errorf("OperatorID = %v, want uuid.Nil（键缺席必须留零值，不得被兜底成某个操作员）", got.OperatorID)
	}
}

// 载荷里的 operator_id 不是合法 UUID 时必须拒绝该条，而不是静默丢弃归属。
func TestUpsertDoffing_InvalidOperatorIDRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	if _, err := client.Lot.Create().
		SetLotNumber("LOT-DOFF-BADOP").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx); err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	doffingID := uuid.New()
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "doffings", Operation: "create", ID: doffingID,
			Data: map[string]interface{}{
				"id":                doffingID.String(),
				"lot_number":        "LOT-DOFF-BADOP",
				"spinning_line_id":  uuid.New().String(),
				"spinning_position": 1,
				"status":            "pending",
				"operator_id":       "not-a-uuid",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied = %d, rejected = %d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) == 0 || !strings.Contains(resp.Errors[0], "operator_id") {
		t.Errorf("错误信息未点名 operator_id：%v", resp.Errors)
	}
}

// 落纱状态流转：同一落纱重传两次，第二次应更新状态而非新建
func TestUpsertDoffing_SecondUploadUpdatesStatus(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	if _, err := client.Lot.Create().
		SetLotNumber("LOT-DOFF-2").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetActualQuantity(0).
		SetStatus(lot.StatusInProgress).
		Save(ctx); err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	doffingID := uuid.New()
	handler := center.NewUploadHandler(client)
	mk := func(status string) *models.UploadRequest {
		return &models.UploadRequest{
			EdgeID: edgeRowID(t, client).String(),
			Entries: []models.UploadEntry{{
				Table: "doffings", Operation: "create", ID: doffingID,
				Data: map[string]interface{}{
					"id": doffingID.String(), "lot_number": "LOT-DOFF-2",
					"spinning_line_id": uuid.New().String(), "spinning_position": 1,
					"status": status,
				},
			}},
		}
	}

	if _, err := handler.HandleUpload(ctx, mk("pending")); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := handler.HandleUpload(ctx, mk("cancelled")); err != nil {
		t.Fatalf("second: %v", err)
	}

	n, err := client.Doffing.Query().Count(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("落纱行数 = %d, want 1（状态流转应更新同一行）", n)
	}
	got, err := client.Doffing.Get(ctx, doffingID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(got.Status) != "cancelled" {
		t.Errorf("Status = %q, want %q", got.Status, "cancelled")
	}
}

// 质检记录落库：按 bobbin_number 解引用父丝饼（不采信载荷的 bobbin_id）。
func TestUpsertBobbinGrade_PersistsWithDereferencedBobbin(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BG-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	centerBobbin, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-BG-1").
		SetLotID(centerLot.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed bobbin: %v", err)
	}

	gradeID := uuid.New()
	inspectorID := uuid.New()
	inspectedAt := time.Now().Add(-time.Hour).Truncate(time.Second)

	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbin_grades", Operation: "create", ID: gradeID,
			Data: map[string]interface{}{
				"id":            gradeID.String(),
				"bobbin_id":     uuid.New().String(), // 陷阱：Edge 本地 UUID，必须忽略
				"bobbin_number": "BOBBIN-BG-1",
				"grade":         "B",
				"is_qualified":  false,
				"inspector_id":  inspectorID.String(),
				"defect_reason": "断丝",
				"inspected_at":  inspectedAt,
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.BobbinGrade.Get(ctx, gradeID)
	if err != nil {
		t.Fatalf("get bobbin grade: %v", err)
	}
	if got.BobbinID != centerBobbin.ID {
		t.Errorf("BobbinID = %v, want %v（应按 bobbin_number 解引用）", got.BobbinID, centerBobbin.ID)
	}
	if got.Grade != "B" {
		t.Errorf("Grade = %q, want %q", got.Grade, "B")
	}
	if got.IsQualified == nil {
		t.Error("IsQualified = NULL, want false（显式 false 被读成了「未陈述」）")
	} else if *got.IsQualified {
		t.Error("IsQualified = true, want false")
	}
	if got.InspectorID != inspectorID {
		t.Errorf("InspectorID = %v, want %v", got.InspectorID, inspectorID)
	}
	if got.DefectReason != "断丝" {
		t.Errorf("DefectReason = %q, want %q", got.DefectReason, "断丝")
	}
	if !got.InspectedAt.UTC().Equal(inspectedAt.UTC()) {
		t.Errorf("InspectedAt = %v, want %v", got.InspectedAt.UTC(), inspectedAt.UTC())
	}
}

// 质检只增不改：同 ID 重传不得新建第二行，也不得覆盖既有结论。
func TestUpsertBobbinGrade_RepublishDoesNotOverwrite(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BG-2").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	if _, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-BG-2").
		SetLotID(centerLot.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx); err != nil {
		t.Fatalf("seed bobbin: %v", err)
	}

	gradeID := uuid.New()
	handler := center.NewUploadHandler(client)
	mk := func(grade string) *models.UploadRequest {
		return &models.UploadRequest{
			EdgeID: edgeRowID(t, client).String(),
			Entries: []models.UploadEntry{{
				Table: "bobbin_grades", Operation: "create", ID: gradeID,
				Data: map[string]interface{}{
					"id":            gradeID.String(),
					"bobbin_number": "BOBBIN-BG-2",
					"grade":         grade,
					"is_qualified":  true,
					"inspected_at":  time.Now(),
				},
			}},
		}
	}

	if _, err := handler.HandleUpload(ctx, mk("B")); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := handler.HandleUpload(ctx, mk("A")); err != nil {
		t.Fatalf("second: %v", err)
	}

	n, err := client.BobbinGrade.Query().Count(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("质检行数 = %d, want 1（同 ID 重传不得新建）", n)
	}
	got, err := client.BobbinGrade.Get(ctx, gradeID)
	if err != nil {
		t.Fatalf("get bobbin grade: %v", err)
	}
	if got.Grade != "B" {
		t.Errorf("Grade = %q, want %q（首次结论不得被重传覆盖）", got.Grade, "B")
	}
}

// 父丝饼未到达：该条必须被拒并计重试，而不是写入空外键。
func TestUpsertBobbinGrade_MissingParentRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	gradeID := uuid.New()
	resp, err := center.NewUploadHandler(client).HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbin_grades", Operation: "create", ID: gradeID,
			Data: map[string]interface{}{
				"id":            gradeID.String(),
				"bobbin_number": "BOBBIN-NOT-YET",
				"grade":         "A",
				"is_qualified":  true,
				"inspected_at":  time.Now(),
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Rejected != 1 || resp.Applied != 0 {
		t.Fatalf("applied=%d rejected=%d, want 0/1（父行未到应计重试）", resp.Applied, resp.Rejected)
	}
	if n, err := client.BobbinGrade.Query().Count(ctx); err != nil {
		t.Fatalf("count: %v", err)
	} else if n != 0 {
		t.Errorf("质检行数 = %d, want 0（不得写入无父行的记录）", n)
	}
}

// inspector_id 是 UUID 列：载荷带非法值时必须拒绝该条，而不是静默丢弃质检员。
func TestUpsertBobbinGrade_InvalidInspectorIDRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BG-3").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	if _, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-BG-3").
		SetLotID(centerLot.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx); err != nil {
		t.Fatalf("seed bobbin: %v", err)
	}

	gradeID := uuid.New()
	resp, err := center.NewUploadHandler(client).HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbin_grades", Operation: "create", ID: gradeID,
			Data: map[string]interface{}{
				"id":            gradeID.String(),
				"bobbin_number": "BOBBIN-BG-3",
				"grade":         "A",
				"is_qualified":  true,
				"inspector_id":  "not-a-uuid",
				"inspected_at":  time.Now(),
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Rejected != 1 || resp.Applied != 0 {
		t.Fatalf("applied=%d rejected=%d, want 0/1（非法 inspector_id 应被拒）", resp.Applied, resp.Rejected)
	}
	if n, err := client.BobbinGrade.Query().Count(ctx); err != nil {
		t.Fatalf("count: %v", err)
	} else if n != 0 {
		t.Errorf("质检行数 = %d, want 0（不得静默丢弃 inspector_id 后落库）", n)
	}
}

// 未知操作（如 upsert/patch）必须被**拒绝**，不得被计为 applied。
//
// 这是原来「update/delete 未实现 → 必须拒绝」用例的替代：update/delete 已
// 实现真实行为（见下方用例），但"未知操作"这一分支仍需守住 —— applyEntry
// 只要漏掉 default 分支并返回 nil，一条什么都没写入的记录就会被回报为
// 「已应用」，正是本同步机制要消灭的那类失败。
func TestUploadHandler_UnknownOperationRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	resp := uploadEntries(t, client, models.UploadEntry{
		Table:     "lots",
		Operation: "upsert",
		ID:        uuid.New(),
		Data:      map[string]interface{}{"lot_number": "LOT-OP-UPSERT"},
	})

	if resp.Applied != 0 {
		t.Errorf("Applied = %d, want 0（未知操作不得计为已应用）", resp.Applied)
	}
	if resp.Rejected != 1 {
		t.Fatalf("Rejected = %d, want 1（errors=%v）", resp.Rejected, resp.Errors)
	}
	// 错误信息必须点名操作类型，否则运维从 errors 里看不出被拒的原因。
	if len(resp.Errors) != 1 || !strings.Contains(resp.Errors[0], "upsert") {
		t.Errorf("Errors = %v, want 含操作名 %q 的一条", resp.Errors, "upsert")
	}
}

// uploadEntries 用当前测试库的权威设备身份提交一批条目。
func uploadEntries(t *testing.T, client *ent.Client, entries ...models.UploadEntry) *models.UploadResponse {
	t.Helper()
	resp, err := center.NewUploadHandler(client).HandleUpload(context.Background(), &models.UploadRequest{
		EdgeID:  edgeRowID(t, client).String(),
		Entries: entries,
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	return resp
}

// seedLot 直接在 Center 落一条批次，模拟「历史/人工创建」的行。
func seedLot(t *testing.T, client *ent.Client, number string) *ent.Lot {
	t.Helper()
	row, err := client.Lot.Create().
		SetLotNumber(number).
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(context.Background())
	if err != nil {
		t.Fatalf("seed lot %s: %v", number, err)
	}
	return row
}

// updateLotEntry 构造一条「整行以 Edge 为准」的批次更新载荷。
//
// update 要求完整记录：载荷缺键的可空字段会按 create 口径落零值/NULL，
// 故这里补全业务字段，再由调用方覆盖关心的一两项。
func updateLotEntry(id uuid.UUID, number string, overrides map[string]interface{}) models.UploadEntry {
	payload := map[string]interface{}{
		"id":               id.String(),
		"lot_number":       number,
		"product_type":     "FDY",
		"planned_quantity": 10,
		"actual_quantity":  0,
		"status":           "in_progress",
	}
	for k, v := range overrides {
		payload[k] = v
	}
	return models.UploadEntry{Table: "lots", Operation: "update", ID: id, Data: payload}
}

// update 命中既有行：原地覆盖业务字段，不新建、不换 ID。
func TestUpdateLot_OverwritesExistingRow(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	row := seedLot(t, client, "LOT-UPD-1")

	resp := uploadEntries(t, client, updateLotEntry(row.ID, "LOT-UPD-1", map[string]interface{}{
		"planned_quantity": 30,
		"actual_quantity":  12,
		"status":           "completed",
	}))
	if resp.Applied != 1 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d, want 1/0; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}

	if n, err := client.Lot.Query().Where(lot.LotNumberEQ("LOT-UPD-1")).Count(ctx); err != nil {
		t.Fatalf("count: %v", err)
	} else if n != 1 {
		t.Errorf("行数 = %d, want 1（update 不得新建行）", n)
	}

	got, err := client.Lot.Get(ctx, row.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.PlannedQuantity != 30 || got.ActualQuantity != 12 || string(got.Status) != "completed" {
		t.Errorf("更新未落库: planned=%d actual=%d status=%q",
			got.PlannedQuantity, got.ActualQuantity, got.Status)
	}
}

// 载荷里的中心权威字段必须被忽略：id、edge_id、is_locked、同步元数据、created_at。
//
// 这些字段或由 Center 维护（同步状态/重试次数），或是历史事实（来源设备、
// 创建时间，schema 里 created_at 还是 Immutable）。若 update 采信载荷，
// 任一持有合法凭证的 Edge 都能改写记录的归属与审计信息。
func TestUpdateLot_IgnoresAuthoritativeFieldsInPayload(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	otherEdge, err := client.Edge.Create().
		SetEdgeCode("edge-other-source").
		SetEdgeName("另一台来源设备").
		SetIPAddress("10.0.0.9").
		Save(ctx)
	if err != nil {
		t.Fatalf("seed edge: %v", err)
	}

	createdAt := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	row, err := client.Lot.Create().
		SetLotNumber("LOT-UPD-HDR-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		SetIsLocked(true).
		SetSyncStatus(lot.SyncStatusSynced).
		SetSyncRetryCount(3).
		SetCreatedAt(createdAt).
		SetEdgeID(otherEdge.ID).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	resp := uploadEntries(t, client, updateLotEntry(row.ID, "LOT-UPD-HDR-1", map[string]interface{}{
		"planned_quantity": 25,
		"status":           "completed",
		// 以下全是伪造值：必须被忽略
		"is_locked":        false,
		"sync_status":      "pending",
		"sync_retry_count": 99,
		"created_at":       time.Now(),
		"edge_id":          uuid.New().String(),
		"lot_id":           uuid.New().String(),
	}))
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Lot.Get(ctx, row.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.PlannedQuantity != 25 || string(got.Status) != "completed" {
		t.Errorf("业务字段未更新: planned=%d status=%q", got.PlannedQuantity, got.Status)
	}
	if !got.IsLocked {
		t.Error("IsLocked 被载荷改写：锁定状态属 Center 管理，边端无权解除")
	}
	if string(got.SyncStatus) != "synced" || got.SyncRetryCount != 3 {
		t.Errorf("同步元数据被改写: status=%q retry=%d", got.SyncStatus, got.SyncRetryCount)
	}
	if !got.CreatedAt.UTC().Equal(createdAt.UTC()) {
		t.Errorf("CreatedAt = %v, want %v（Immutable 字段不得改写）", got.CreatedAt, createdAt)
	}
	if got.EdgeID != otherEdge.ID {
		t.Errorf("EdgeID = %v, want %v（来源设备是历史事实，不得覆盖）", got.EdgeID, otherEdge.ID)
	}
}

// update 目标不存在：拒绝而不是补建。
//
// 部分载荷补建会写出半截行；create 本身是幂等 upsert，重发 create 才是
// 恢复通道。静默补建还会掩盖丢失的 create —— 那正是要暴露的故障。
func TestUpdateLot_MissingTargetRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	missingID := uuid.New()
	resp := uploadEntries(t, client, updateLotEntry(missingID, "LOT-UPD-MISSING", nil))

	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 ||
		!strings.Contains(resp.Errors[0], "update") || !strings.Contains(resp.Errors[0], "lots") {
		t.Errorf("Errors = %v, want 一条同时点名操作与表名的错误", resp.Errors)
	}
	if n, err := client.Lot.Query().Where(lot.LotNumberEQ("LOT-UPD-MISSING")).Count(ctx); err != nil {
		t.Fatalf("count: %v", err)
	} else if n != 0 {
		t.Errorf("行数 = %d, want 0（update 不得补建）", n)
	}
}

// 业务编号是 update 的定位与校验依据，缺失即拒绝（部分更新的最低守门）。
func TestUpdateLot_MissingBusinessKeyRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	row := seedLot(t, client, "LOT-UPD-NOKEY")

	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "lots", Operation: "update", ID: row.ID,
		Data: map[string]interface{}{"id": row.ID.String(), "planned_quantity": 99},
	})
	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 || !strings.Contains(resp.Errors[0], "lot_number") {
		t.Errorf("Errors = %v, want 点名缺失的 lot_number", resp.Errors)
	}

	got, err := client.Lot.Get(ctx, row.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.PlannedQuantity != 10 {
		t.Errorf("PlannedQuantity = %d, want 10（被拒的条目不得落库）", got.PlannedQuantity)
	}
}

// 载荷业务编号与命中的行不一致时拒绝：否则会把 A 的数据写到 B 上。
func TestUpdateLot_BusinessKeyMismatchRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	rowA := seedLot(t, client, "LOT-UPD-A")
	rowB := seedLot(t, client, "LOT-UPD-B")

	// entry.ID 命中 A，但载荷声明的是 B 的编号
	resp := uploadEntries(t, client, updateLotEntry(rowA.ID, "LOT-UPD-B", map[string]interface{}{
		"planned_quantity": 99,
	}))
	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 || !strings.Contains(resp.Errors[0], "不一致") {
		t.Errorf("Errors = %v, want 说明编号不一致", resp.Errors)
	}

	for _, row := range []*ent.Lot{rowA, rowB} {
		got, err := client.Lot.Get(ctx, row.ID)
		if err != nil {
			t.Fatalf("get %s: %v", row.LotNumber, err)
		}
		if got.PlannedQuantity != 10 {
			t.Errorf("%s PlannedQuantity = %d, want 10（被拒的条目不得落库）",
				row.LotNumber, got.PlannedQuantity)
		}
	}
}

// ID 未命中但业务编号命中：认领 Center 既有行并保留其 ID。
//
// 与 create 的认领契约一致：两端 UUID 由各自生成，业务编号才是跨端身份；
// Center 侧 lot_id 引用（落纱/丝饼）指向既有行，换 ID 会断开。
func TestUpdateLot_ClaimsExistingByLotNumber(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	center := seedLot(t, client, "LOT-UPD-CLAIM")
	edgeLocalID := uuid.New()

	resp := uploadEntries(t, client, updateLotEntry(edgeLocalID, "LOT-UPD-CLAIM", map[string]interface{}{
		"planned_quantity": 77,
		"status":           "completed",
	}))
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	if n, err := client.Lot.Query().Where(lot.LotNumberEQ("LOT-UPD-CLAIM")).Count(ctx); err != nil {
		t.Fatalf("count: %v", err)
	} else if n != 1 {
		t.Errorf("行数 = %d, want 1（应认领既有行，不得新建）", n)
	}
	got, err := client.Lot.Get(ctx, center.ID)
	if err != nil {
		t.Fatalf("get center row: %v", err)
	}
	if got.PlannedQuantity != 77 {
		t.Errorf("PlannedQuantity = %d, want 77（应更新认领到的 Center 行）", got.PlannedQuantity)
	}
	if _, err := client.Lot.Get(ctx, edgeLocalID); !ent.IsNotFound(err) {
		t.Errorf("Edge 本地 ID 的行不应存在: err=%v", err)
	}
}

// 顶层 ID 与载荷 ID 不一致时拒绝：任选一个都可能改到另一行。
func TestUpdateLot_ConflictingIDsRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	row := seedLot(t, client, "LOT-UPD-CONFLICT")
	otherID := uuid.New()

	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "lots", Operation: "update", ID: otherID,
		Data: map[string]interface{}{
			"id":               row.ID.String(),
			"lot_number":       "LOT-UPD-CONFLICT",
			"product_type":     "FDY",
			"planned_quantity": 99,
			"status":           "completed",
		},
	})
	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 || !strings.Contains(resp.Errors[0], "不一致") {
		t.Errorf("Errors = %v, want 说明 ID 不一致", resp.Errors)
	}

	got, err := client.Lot.Get(ctx, row.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.PlannedQuantity != 10 {
		t.Errorf("PlannedQuantity = %d, want 10（被拒的条目不得落库）", got.PlannedQuantity)
	}
}

// entryRecordID 的五种身份形态：两者一致 / 仅顶层 / 仅载荷 / 不一致 / 都缺失。
//
// 通过公开的 update 路径验证：helper 是未导出的，但它的可观测契约就是
// 「同一条 update 是命中、拒绝还是因缺 ID 拒绝」。
func TestUpdateLot_EntryIDResolution(t *testing.T) {
	cases := []struct {
		name        string
		topLevel    func(rowID uuid.UUID) uuid.UUID
		payloadID   func(rowID uuid.UUID) string
		wantApplied int
		wantErrSub  string
	}{
		{
			name:        "两者一致",
			topLevel:    func(rowID uuid.UUID) uuid.UUID { return rowID },
			payloadID:   func(rowID uuid.UUID) string { return rowID.String() },
			wantApplied: 1,
		},
		{
			name:        "仅顶层",
			topLevel:    func(rowID uuid.UUID) uuid.UUID { return rowID },
			wantApplied: 1,
		},
		{
			name:        "仅载荷",
			payloadID:   func(rowID uuid.UUID) string { return rowID.String() },
			wantApplied: 1,
		},
		{
			name:       "不一致",
			topLevel:   func(uuid.UUID) uuid.UUID { return uuid.New() },
			payloadID:  func(rowID uuid.UUID) string { return rowID.String() },
			wantErrSub: "不一致",
		},
		{
			name:       "都缺失",
			wantErrSub: "id",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := setupTestClient(t)
			defer client.Close()

			row := seedLot(t, client, "LOT-UPD-ID")
			entry := updateLotEntry(row.ID, "LOT-UPD-ID", map[string]interface{}{
				"status": "completed",
			})
			// 先清空两种来源，再按用例注入
			entry.ID = uuid.Nil
			delete(entry.Data, "id")
			if tc.topLevel != nil {
				entry.ID = tc.topLevel(row.ID)
			}
			if tc.payloadID != nil {
				entry.Data["id"] = tc.payloadID(row.ID)
			}

			resp := uploadEntries(t, client, entry)
			if resp.Applied != tc.wantApplied {
				t.Fatalf("applied = %d, want %d; errors=%v", resp.Applied, tc.wantApplied, resp.Errors)
			}
			if tc.wantApplied == 0 {
				if resp.Rejected != 1 {
					t.Fatalf("rejected = %d, want 1", resp.Rejected)
				}
				if len(resp.Errors) != 1 || !strings.Contains(resp.Errors[0], tc.wantErrSub) {
					t.Errorf("Errors = %v, want 含 %q", resp.Errors, tc.wantErrSub)
				}
			}
		})
	}
}

// bobbin_grades 只增不改：质检结论是历史事实，update 必须显式拒绝（delete 允许）。
func TestUpdateBobbinGrade_Rejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	gradeID := uuid.New()
	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbin_grades", Operation: "update", ID: gradeID,
		Data: map[string]interface{}{
			"id":            gradeID.String(),
			"bobbin_number": "BOBBIN-UPD-GRADE",
			"grade":         "A",
		},
	})
	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 || !strings.Contains(resp.Errors[0], "只增不改") {
		t.Errorf("Errors = %v, want 说明只增不改", resp.Errors)
	}
}

// update 落纱：doffings 无业务编号，按 ID 命中后复用 create 的更新段落库。
func TestUpdateDoffing_UpdatesInPlace(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	lotRow := seedLot(t, client, "LOT-UPD-DOFF")
	doffingID := uuid.New()
	lineID := uuid.New()

	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "doffings", Operation: "create", ID: doffingID,
		Data: map[string]interface{}{
			"id":                doffingID.String(),
			"lot_number":        "LOT-UPD-DOFF",
			"spinning_line_id":  lineID.String(),
			"spinning_position": 1,
			"status":            "pending",
		},
	}); resp.Applied != 1 {
		t.Fatalf("create applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "doffings", Operation: "update", ID: doffingID,
		Data: map[string]interface{}{
			"id":                doffingID.String(),
			"lot_number":        "LOT-UPD-DOFF",
			"spinning_line_id":  lineID.String(),
			"spinning_position": 4,
			"status":            "cancelled",
		},
	})
	if resp.Applied != 1 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d, want 1/0; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}

	got, err := client.Doffing.Get(ctx, doffingID)
	if err != nil {
		t.Fatalf("get doffing: %v", err)
	}
	if string(got.Status) != "cancelled" || got.SpinningPosition != 4 {
		t.Errorf("更新未落库: status=%q position=%d", got.Status, got.SpinningPosition)
	}
	if got.LotID != lotRow.ID {
		t.Errorf("LotID = %v, want %v", got.LotID, lotRow.ID)
	}
}

// delete 命中记录：行消失且计 applied。
func TestDeleteBobbin_RemovesRow(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	seedLot(t, client, "LOT-DEL-1")
	bobbinID := uuid.New()
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbins", Operation: "create", ID: bobbinID,
		Data: map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-DEL-1",
			"lot_number":        "LOT-DEL-1",
			"spinning_position": 1,
			"gross_weight":      5.0,
			"net_weight":        4.5,
			"status":            "producing",
		},
	}); resp.Applied != 1 {
		t.Fatalf("create applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbins", Operation: "delete", ID: bobbinID,
	})
	if resp.Applied != 1 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d, want 1/0; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if exists, err := client.Bobbin.Query().Where(bobbin.IDEQ(bobbinID)).Exist(ctx); err != nil {
		t.Fatalf("exist: %v", err)
	} else if exists {
		t.Error("丝锭行仍存在：delete 未生效")
	}
}

// delete 不存在的记录：后置条件（不存在）本就成立，两次都应计 applied，
// 且不产生 errors。这是唯一「未写任何行却计 applied」的情形。
func TestDeleteLot_MissingIsIdempotentSuccess(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	missingID := uuid.New()
	for i := 0; i < 2; i++ {
		resp := uploadEntries(t, client, models.UploadEntry{
			Table: "lots", Operation: "delete", ID: missingID,
		})
		if resp.Applied != 1 || resp.Rejected != 0 || len(resp.Errors) != 0 {
			t.Fatalf("第 %d 次: applied=%d rejected=%d errors=%v, want 1/0/[]",
				i+1, resp.Applied, resp.Rejected, resp.Errors)
		}
	}
}

// 删除仍有子记录的批次：外键 NoAction 阻止，计 rejected 且父行完整保留。
func TestDeleteLot_WithChildrenRejectedByForeignKey(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	lotRow := seedLot(t, client, "LOT-DEL-PARENT")
	bobbinID := uuid.New()
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbins", Operation: "create", ID: bobbinID,
		Data: map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-DEL-CHILD",
			"lot_number":        "LOT-DEL-PARENT",
			"spinning_position": 1,
			"gross_weight":      5.0,
			"net_weight":        4.5,
			"status":            "producing",
		},
	}); resp.Applied != 1 {
		t.Fatalf("seed bobbin: applied = %d; errors=%v", resp.Applied, resp.Errors)
	}

	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "lots", Operation: "delete", ID: lotRow.ID,
	})
	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 ||
		!strings.Contains(resp.Errors[0], "delete") ||
		!strings.Contains(resp.Errors[0], "lots") ||
		!strings.Contains(resp.Errors[0], "引用") {
		t.Errorf("Errors = %v, want 点名 delete/lots 且说明被引用", resp.Errors)
	}

	if _, err := client.Lot.Get(ctx, lotRow.ID); err != nil {
		t.Errorf("批次行应保留: %v", err)
	}
	if exists, err := client.Bobbin.Query().Where(bobbin.IDEQ(bobbinID)).Exist(ctx); err != nil {
		t.Fatalf("exist: %v", err)
	} else if !exists {
		t.Error("子丝锭不应被删除：delete 不做级联")
	}
}

// delete 载荷声明的编号与 ID 命中的行不一致时必须拒绝：
// 否则会静默删掉「ID 指向的行」而不是「编号声明的行」，破坏性远大于 update。
func TestDeleteLot_BusinessKeyMismatchRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	lotA := seedLot(t, client, "LOT-DEL-MISMATCH-A")
	seedLot(t, client, "LOT-DEL-MISMATCH-B")

	// 用 A 的 ID，却声明 B 的编号
	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "lots", Operation: "delete", ID: lotA.ID,
		Data: map[string]interface{}{"lot_number": "LOT-DEL-MISMATCH-B"},
	})
	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 0/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 ||
		!strings.Contains(resp.Errors[0], "delete") ||
		!strings.Contains(resp.Errors[0], "不一致") {
		t.Errorf("Errors = %v, want 点名 delete 且说明编号不一致", resp.Errors)
	}

	// A 必须完好保留
	if _, err := client.Lot.Get(ctx, lotA.ID); err != nil {
		t.Errorf("批次 A 应保留（不得误删）: %v", err)
	}
}

// Edge 发送的 barrel_position 必须落库；create 与 update 两条路径都要保留。
// 缺键时用 Nillable setter 跳过，避免 0 触发 Min(1) 校验失败。
func TestUpsertBobbin_PersistsBarrelPosition(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	seedLot(t, client, "LOT-BARREL-POS")
	bobbinID := uuid.New()
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbins", Operation: "create", ID: bobbinID,
		Data: map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-BARREL-POS",
			"lot_number":        "LOT-BARREL-POS",
			"spinning_position": 1,
			"gross_weight":      5.0,
			"net_weight":        4.5,
			"status":            "producing",
			"barrel_position":   3,
		},
	}); resp.Applied != 1 {
		t.Fatalf("create: applied=%d errors=%v", resp.Applied, resp.Errors)
	}

	row, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if row.BarrelPosition != 3 {
		t.Errorf("create 后 BarrelPosition = %d, want 3（Edge 已发送却被丢弃）", row.BarrelPosition)
	}

	// update 改到 5，必须生效
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbins", Operation: "update", ID: bobbinID,
		Data: map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-BARREL-POS",
			"lot_number":        "LOT-BARREL-POS",
			"spinning_position": 1,
			"gross_weight":      5.0,
			"net_weight":        4.5,
			"status":            "producing",
			"barrel_position":   5,
		},
	}); resp.Applied != 1 {
		t.Fatalf("update: applied=%d errors=%v", resp.Applied, resp.Errors)
	}
	row, err = client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("reload after update: %v", err)
	}
	if row.BarrelPosition != 5 {
		t.Errorf("update 后 BarrelPosition = %d, want 5", row.BarrelPosition)
	}
}

// 删除托盘：bobbins.pallet_id 是 SetNull，丝锭保留但解除挂载（显式契约）。
func TestDeletePallet_NullsBobbinReference(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	seedLot(t, client, "LOT-DEL-PAL")
	palletID := uuid.New()
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "pallets", Operation: "create", ID: palletID,
		Data: map[string]interface{}{
			"id":          palletID.String(),
			"pallet_code": "PLT-DEL-1",
			"lot_number":  "LOT-DEL-PAL",
			"level":       1,
			"status":      "completed",
		},
	}); resp.Applied != 1 {
		t.Fatalf("seed pallet: applied = %d; errors=%v", resp.Applied, resp.Errors)
	}

	bobbinID := uuid.New()
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbins", Operation: "create", ID: bobbinID,
		Data: map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-DEL-PAL",
			"lot_number":        "LOT-DEL-PAL",
			"pallet_code":       "PLT-DEL-1",
			"spinning_position": 1,
			"gross_weight":      5.0,
			"net_weight":        4.5,
			"status":            "packed",
		},
	}); resp.Applied != 1 {
		t.Fatalf("seed bobbin: applied = %d; errors=%v", resp.Applied, resp.Errors)
	}

	resp := uploadEntries(t, client, models.UploadEntry{
		Table: "pallets", Operation: "delete", ID: palletID,
	})
	if resp.Applied != 1 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d, want 1/0; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if _, err := client.Pallet.Get(ctx, palletID); !ent.IsNotFound(err) {
		t.Errorf("托盘应已删除: err=%v", err)
	}

	got, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("丝锭不应被删除: %v", err)
	}
	if got.PalletID != uuid.Nil {
		t.Errorf("PalletID = %v, want nil（SetNull 应解除挂载）", got.PalletID)
	}
}

// 同一批内 delete 必须子先父后：载荷父先子后，排序器仍应保证整批成功。
func TestDeleteBatch_DeletesChildrenBeforeParents(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	lotRow := seedLot(t, client, "LOT-DEL-BATCH")
	bobbinID := uuid.New()
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbins", Operation: "create", ID: bobbinID,
		Data: map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-DEL-BATCH",
			"lot_number":        "LOT-DEL-BATCH",
			"spinning_position": 1,
			"gross_weight":      5.0,
			"net_weight":        4.5,
			"status":            "producing",
		},
	}); resp.Applied != 1 {
		t.Fatalf("seed bobbin: applied = %d; errors=%v", resp.Applied, resp.Errors)
	}

	gradeID := uuid.New()
	if resp := uploadEntries(t, client, models.UploadEntry{
		Table: "bobbin_grades", Operation: "create", ID: gradeID,
		Data: map[string]interface{}{
			"id":            gradeID.String(),
			"bobbin_number": "BOBBIN-DEL-BATCH",
			"grade":         "A",
		},
	}); resp.Applied != 1 {
		t.Fatalf("seed bobbin grade: applied = %d; errors=%v", resp.Applied, resp.Errors)
	}

	// 载荷故意父先子后：排序器必须重排为 grade → bobbin → lot
	resp := uploadEntries(t, client,
		models.UploadEntry{Table: "lots", Operation: "delete", ID: lotRow.ID},
		models.UploadEntry{Table: "bobbin_grades", Operation: "delete", ID: gradeID},
		models.UploadEntry{Table: "bobbins", Operation: "delete", ID: bobbinID},
	)
	if resp.Applied != 3 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d, want 3/0; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if n, err := client.Lot.Query().Count(ctx); err != nil {
		t.Fatalf("count lots: %v", err)
	} else if n != 0 {
		t.Errorf("lots 行数 = %d, want 0", n)
	}
	if n, err := client.Bobbin.Query().Count(ctx); err != nil {
		t.Fatalf("count bobbins: %v", err)
	} else if n != 0 {
		t.Errorf("bobbins 行数 = %d, want 0", n)
	}
	if n, err := client.BobbinGrade.Query().Count(ctx); err != nil {
		t.Fatalf("count bobbin_grades: %v", err)
	} else if n != 0 {
		t.Errorf("bobbin_grades 行数 = %d, want 0", n)
	}
}

// 同批 create 后 update 同一批次：按载荷顺序执行，两条都 applied，终态取 update 值。
func TestUploadBatch_CreateThenUpdateSameLot(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	lotID := uuid.New()
	resp := uploadEntries(t, client,
		models.UploadEntry{
			Table: "lots", Operation: "create", ID: lotID,
			Data: map[string]interface{}{
				"id": lotID.String(), "lot_number": "LOT-MIX-1",
				"product_type": "FDY", "planned_quantity": 10,
				"actual_quantity": 0, "status": "in_progress",
			},
		},
		models.UploadEntry{
			Table: "lots", Operation: "update", ID: lotID,
			Data: map[string]interface{}{
				"id": lotID.String(), "lot_number": "LOT-MIX-1",
				"product_type": "FDY", "planned_quantity": 42,
				"actual_quantity": 7, "status": "completed",
			},
		},
	)
	if resp.Applied != 2 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d, want 2/0; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}

	got, err := client.Lot.Get(ctx, lotID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.PlannedQuantity != 42 || string(got.Status) != "completed" {
		t.Errorf("终态应为 update 的值: planned=%d status=%q", got.PlannedQuantity, got.Status)
	}
}

// 混合批：一条 update 成功、一条目标不存在 —— applied/rejected 各计 1，
// errors 只有一条且点名 update。
func TestUploadBatch_MixedUpdateResults(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()

	okRow := seedLot(t, client, "LOT-MIX-OK")
	resp := uploadEntries(t, client,
		updateLotEntry(okRow.ID, "LOT-MIX-OK", map[string]interface{}{"status": "completed"}),
		updateLotEntry(uuid.New(), "LOT-MIX-MISSING", nil),
	)
	if resp.Applied != 1 || resp.Rejected != 1 {
		t.Fatalf("applied=%d rejected=%d, want 1/1; errors=%v", resp.Applied, resp.Rejected, resp.Errors)
	}
	if len(resp.Errors) != 1 || !strings.Contains(resp.Errors[0], "update") {
		t.Errorf("Errors = %v, want 只有一条且点名 update", resp.Errors)
	}
}

// is_qualified 键缺席时必须落 NULL，而不是被顶替成 true 或 false。
//
// 三态字段的「未陈述」是独立事实：若缺席落成 true，一枚现场根本没下结论的丝饼
// 会被记成「质检合格」—— 安全相关字段朝乐观方向的反转，且该表只增不改，无法
// 纠正。显式 true/false 的路径由 TestUpsertBobbinGrade_PersistsWithDereferencedBobbin
// 覆盖，本用例只钉缺席这一态。
func TestUpsertBobbinGrade_AbsentIsQualifiedIsNull(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BG-DEFAULT").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	if _, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-BG-DEFAULT").
		SetLotID(centerLot.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx); err != nil {
		t.Fatalf("seed bobbin: %v", err)
	}

	gradeID := uuid.New()
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbin_grades", Operation: "create", ID: gradeID,
			Data: map[string]interface{}{
				"id":            gradeID.String(),
				"bobbin_number": "BOBBIN-BG-DEFAULT",
				"grade":         "A",
				// is_qualified 故意缺席
				"inspected_at": time.Now(),
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.BobbinGrade.Get(ctx, gradeID)
	if err != nil {
		t.Fatalf("get bobbin grade: %v", err)
	}
	if got.IsQualified != nil {
		t.Errorf("IsQualified = %v, want NULL（键缺席必须落 NULL，不得被推断成一个结论）", *got.IsQualified)
	}
}

// 丝锭按 pallet_code 解引用托盘：载荷里的 pallet_id 是 Edge 本地 UUID，
// 不得采信；Center 必须挂到按编号查到的那一行上。
//
// 这条关联是整个包装链的接缝：载荷带 pallet_code 却解不到父行时若静默
// 当成「无托盘」，已包装的丝锭会被永久记成散锭，托盘详情页也永远空着。
func TestUploadBobbin_DereferencesParentPalletByCode(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-PAL-DEREF-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	// Center 侧已有托盘（UUID 与 Edge 本地不同）
	centerPallet, err := client.Pallet.Create().
		SetPalletCode("PLT-DEREF-1").
		SetLotID(centerLot.ID).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed pallet: %v", err)
	}

	edgeLocalPalletID := uuid.New() // Edge 本地托盘 UUID，Center 不认识
	bobbinID := uuid.New()

	handler := center.NewUploadHandler(client)
	upload := func(palletCode string) *models.UploadResponse {
		data := map[string]interface{}{
			"id":                bobbinID.String(),
			"bobbin_number":     "BOBBIN-PAL-DEREF-1",
			"lot_number":        "LOT-PAL-DEREF-1",
			"pallet_id":         edgeLocalPalletID.String(), // 陷阱：会被忽略
			"spinning_position": 1,
			"gross_weight":      5.4,
			"net_weight":        5.0,
			"status":            "packed",
		}
		if palletCode != "" {
			data["pallet_code"] = palletCode // 真依据
		}
		resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
			EdgeID: edgeRowID(t, client).String(),
			Entries: []models.UploadEntry{{
				Table: "bobbins", Operation: "create", ID: bobbinID, Data: data,
			}},
		})
		if err != nil {
			t.Fatalf("HandleUpload: %v", err)
		}
		return resp
	}

	if resp := upload("PLT-DEREF-1"); resp.Applied != 1 {
		t.Fatalf("applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}

	got, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("get bobbin: %v", err)
	}
	if got.PalletID != centerPallet.ID {
		t.Errorf("PalletID = %v, want %v（必须按编号解引用到 Center 的托盘）",
			got.PalletID, centerPallet.ID)
	}
	if got.PalletID == edgeLocalPalletID {
		t.Error("采信了载荷中的 pallet_id —— 两端主键不一致，会挂到不存在的行")
	}

	// 第二遍走 updateBobbinRow（认领路径），同样必须按编号解引用。
	// 载荷此时不带 pallet_code（同一托盘尚未重传），Nillable 语义应保留既有关联。
	if resp := upload(""); resp.Applied != 1 {
		t.Fatalf("second pass applied = %d, want 1; errors=%v", resp.Applied, resp.Errors)
	}
	got2, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("get bobbin after second pass: %v", err)
	}
	if got2.PalletID != centerPallet.ID {
		t.Errorf("第二遍后 PalletID = %v, want %v（载荷未带 pallet_code 不得清除既有关联）",
			got2.PalletID, centerPallet.ID)
	}
}

// 带 pallet_code 却查不到父托盘时，该条目必须计重试，不能静默当散锭。
func TestUploadBobbin_MissingPalletRejected(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	if _, err := client.Lot.Create().
		SetLotNumber("LOT-PAL-MISS-1").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx); err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	bobbinID := uuid.New()
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{{
			Table: "bobbins", Operation: "create", ID: bobbinID,
			Data: map[string]interface{}{
				"id":            bobbinID.String(),
				"bobbin_number": "BOBBIN-PAL-MISS-1",
				"lot_number":    "LOT-PAL-MISS-1",
				"pallet_code":   "PLT-NOT-ARRIVED",
				"status":        "packed",
			},
		}},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}

	if resp.Applied != 0 || resp.Rejected != 1 {
		t.Errorf("applied=%d rejected=%d, want 0/1（父托盘未到必须计重试）",
			resp.Applied, resp.Rejected)
	}
	if exists, err := client.Bobbin.Query().Where(bobbin.IDEQ(bobbinID)).Exist(ctx); err != nil {
		t.Fatalf("check bobbin: %v", err)
	} else if exists {
		t.Error("父托盘未到时不得落库：否则丝锭的包装关联会永久为空")
	}
}

// 托盘与丝锭同批到达时必须先处理托盘 —— entityDependencyOrder 的排序保证。
// 若托盘排在丝锭之后，丝锭解引用失败，整条包装链断在第一批数据上。
func TestHandleUpload_SortsPalletsBeforeBobbins(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	lotID := uuid.New()
	palletID := uuid.New()
	bobbinID := uuid.New()

	// 刻意乱序：丝锭条目先于托盘条目
	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{
			{
				Table: "bobbins", Operation: "create", ID: bobbinID,
				Data: map[string]interface{}{
					"id":                bobbinID.String(),
					"bobbin_number":     "BOBBIN-PAL-ORDER-1",
					"lot_number":        "LOT-PAL-ORDER-1",
					"pallet_code":       "PLT-PAL-ORDER-1",
					"spinning_position": 1,
					"gross_weight":      5.4,
					"net_weight":        5.0,
					"status":            "packed",
				},
			},
			{
				Table: "pallets", Operation: "create", ID: palletID,
				Data: map[string]interface{}{
					"id":          palletID.String(),
					"pallet_code": "PLT-PAL-ORDER-1",
					"lot_number":  "LOT-PAL-ORDER-1",
					"level":       1,
					"status":      "building",
				},
			},
			{
				Table: "lots", Operation: "create", ID: lotID,
				Data: map[string]interface{}{
					"id":               lotID.String(),
					"lot_number":       "LOT-PAL-ORDER-1",
					"product_type":     "FDY",
					"planned_quantity": 100,
					"status":           "in_progress",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 3 || resp.Rejected != 0 {
		t.Fatalf("applied=%d rejected=%d, want 3/0; errors=%v",
			resp.Applied, resp.Rejected, resp.Errors)
	}

	got, err := client.Bobbin.Get(ctx, bobbinID)
	if err != nil {
		t.Fatalf("get bobbin: %v", err)
	}
	pallet, err := client.Pallet.Get(ctx, palletID)
	if err != nil {
		t.Fatalf("get pallet: %v", err)
	}
	if got.PalletID != pallet.ID {
		t.Errorf("PalletID = %v, want %v（同批到达时托盘必须先于丝锭处理）",
			got.PalletID, pallet.ID)
	}
}

// 评分类字段必须从载荷落到 Center 的 bobbin_grade。
//
// 这三列此前 Center 端完全不写（报表 spec §6 缺口 A 的另一半）：
// 即便 Edge 侧录了分，落不下来报表照样是空的。本用例把「载荷 → 落库」
// 这一段钉死，含空对象/缺键时保持 NULL 的反向断言。
func TestUpsertBobbinGrade_PersistsScoresAndDetails(t *testing.T) {
	client := setupTestClient(t)
	defer client.Close()
	ctx := context.Background()

	centerLot, err := client.Lot.Create().
		SetLotNumber("LOT-BG-SCORES").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(10).
		Save(ctx)
	if err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	if _, err := client.Bobbin.Create().
		SetBobbinNumber("BOBBIN-BG-SCORES").
		SetLotID(centerLot.ID).
		SetSpinningPosition(1).
		SetGrossWeight(1.5).
		SetNetWeight(1.2).
		Save(ctx); err != nil {
		t.Fatalf("seed bobbin: %v", err)
	}

	scoredID := uuid.New()
	unscoredID := uuid.New()

	handler := center.NewUploadHandler(client)
	resp, err := handler.HandleUpload(ctx, &models.UploadRequest{
		EdgeID: edgeRowID(t, client).String(),
		Entries: []models.UploadEntry{
			{
				Table: "bobbin_grades", Operation: "create", ID: scoredID,
				Data: map[string]interface{}{
					"id":            scoredID.String(),
					"bobbin_number": "BOBBIN-BG-SCORES",
					"grade":         "A",
					"scores": map[string]interface{}{
						"sorting": 92.0, "weight": 88.0, "final": 90.0, "vision": 85.0, "knitting": 80.0,
					},
					"inspection_details": map[string]interface{}{
						"appearance": "pass", "broken_ends": "fail",
					},
					"final_score": 87.5,
				},
			},
			{
				// 未录入：三个键全部缺席
				Table: "bobbin_grades", Operation: "create", ID: unscoredID,
				Data: map[string]interface{}{
					"id":            unscoredID.String(),
					"bobbin_number": "BOBBIN-BG-SCORES",
					"grade":         "B",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("HandleUpload: %v", err)
	}
	if resp.Applied != 2 {
		t.Fatalf("applied = %d, want 2; errors=%v", resp.Applied, resp.Errors)
	}

	scored, err := client.BobbinGrade.Get(ctx, scoredID)
	if err != nil {
		t.Fatalf("get scored grade: %v", err)
	}
	if len(scored.Scores) != 5 {
		t.Fatalf("scores 项数 = %d, want 5: %+v", len(scored.Scores), scored.Scores)
	}
	if v, ok := scored.Scores["knitting"].(float64); !ok || v != 80 {
		t.Errorf("scores[knitting] = %#v, want 80", scored.Scores["knitting"])
	}
	if len(scored.InspectionDetails) != 2 {
		t.Errorf("inspection_details 项数 = %d, want 2", len(scored.InspectionDetails))
	}
	if scored.FinalScore != 87.5 {
		t.Errorf("final_score = %v, want 87.5", scored.FinalScore)
	}

	unscored, err := client.BobbinGrade.Get(ctx, unscoredID)
	if err != nil {
		t.Fatalf("get unscored grade: %v", err)
	}
	if len(unscored.Scores) != 0 {
		t.Errorf("未录入的 scores = %+v, want 空", unscored.Scores)
	}
	if len(unscored.InspectionDetails) != 0 {
		t.Errorf("未录入的 inspection_details = %+v, want 空", unscored.InspectionDetails)
	}
	if unscored.FinalScore != 0 {
		t.Errorf("未录入的 final_score = %v, want 0（NULL）", unscored.FinalScore)
	}
}
