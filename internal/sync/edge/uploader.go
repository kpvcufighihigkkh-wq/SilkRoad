package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/alarm"
	"github.com/yourusername/igh-silkroad/internal/database/ent/barrel"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbin"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbingrade"
	"github.com/yourusername/igh-silkroad/internal/database/ent/carton"
	"github.com/yourusername/igh-silkroad/internal/database/ent/doffing"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/database/ent/module"
	"github.com/yourusername/igh-silkroad/internal/database/ent/pallet"
	"github.com/yourusername/igh-silkroad/internal/sync/models"
)

const (
	// maxRetryCount 超过此次数的记录不再重试，等待人工介入
	maxRetryCount = 5

	// uploadBatchSize 单次上传的最大条数
	uploadBatchSize = 100
)

// markableTables 需要维护同步状态的表，供 markSynced / markRetried /
// markExhausted 遍历。
//
// 注意：这比实际采集的表更多。未采集的表不会有新记录进入 pending，
// 但历史上（或人工修补后）已存在的 pending 行仍需被正确标记 ——
// 尤其是 markExhausted 要把重试超限的行翻成 failed，否则它们会
// 永远停留在 pending 且不被采集，成为不可见的积压。
var markableTables = []string{"lots", "doffings", "barrels", "pallets", "cartons", "modules", "bobbins", "bobbin_grades", "alarms"}

// uploadableEntity 一个可上传实体：表名与采集函数
type uploadableEntity struct {
	table   string
	collect func(ctx context.Context, limit int) ([]models.UploadEntry, error)
}

// Uploader 负责把 Edge 本地的待同步记录推送到 Center
type Uploader struct {
	client    *ent.Client
	edgeID    string
	centerURL string
	token     string
	http      *http.Client

	// uploadMu 保证同一时刻只有一次上传在飞行。
	//
	// 用 TryLock 直接跳过而不是排队等待，因为「串行化并不等于去重」：
	// 一次失败的上传会让记录保持 pending，排在后面的调用者重新读取
	// 后会再次烧掉同一批记录的重试次数。5 次并发与 5 次串行都会把
	// retry_count 从 1 推到 5，直接触发 markExhausted。
	// 跳过则是安全的：记录仍是 pending，下一次触发会重新采集。
	uploadMu sync.Mutex
}

// NewUploader 创建上传器
func NewUploader(client *ent.Client, edgeID, centerURL, token string) *Uploader {
	return &Uploader{
		client:    client,
		edgeID:    edgeID,
		centerURL: centerURL,
		token:     token,
		http:      &http.Client{Timeout: 30 * time.Second},
	}
}

// collectors 返回启用采集的实体，顺序即外键依赖顺序：被引用者先上传。
//
// 只采集 Center 的 handleCreate（center/handler.go）真正接受的表：
// 目前是 lots、doffings、bobbins 与 bobbin_grades。
//
// 不在此列表中的表不会被采集，因而其记录保持 pending 且 retry_count 不变 ——
// 这是「延后」而非「丢弃」，等 Center 支持后加上来即可同步。
// 反之，采集了却被 Center 以 unknown table 拒绝的记录，会在重试上限后
// 被标记为 failed，而本仓库没有任何回收路径 —— 那才是真正的数据丢失。
//
// 重新加入的条件（两者都必须满足）：
//   - doffings：Center 的 handleCreate 已增加 "doffings" 分支 —— 已满足，故已加入
//   - bobbin_grades：Center 的 handleCreate 已增加 "bobbin_grades" 分支 —— 已满足，故已加入
//   - barrels：Center 的 handleCreate 已增加 "barrels" 分支 —— 已满足，故已加入
func (u *Uploader) collectors() []uploadableEntity {
	return []uploadableEntity{
		{table: "lots", collect: u.collectLots},
		{table: "doffings", collect: u.collectDoffings}, // Center 已实现接收
		// 桶先于丝锭：bobbin 载荷里的 barrel_number 依赖桶已到达 Center。
		{table: "barrels", collect: u.collectBarrels},
		// 托盘先于丝锭：bobbin 载荷里的 pallet_code 依赖托盘已到达 Center。
		{table: "pallets", collect: u.collectPallets},
		// 纸箱先于丝锭：bobbin 载荷里的 carton_number 依赖纸箱已到达 Center。
		{table: "cartons", collect: u.collectCartons},
		// 吊车引用两个桶，故排在 barrels 之后。
		{table: "modules", collect: u.collectModules},
		{table: "bobbins", collect: u.BobbinQuery},
		// 放在 bobbins 之后：bobbin_grades.bobbin_id 引用丝饼，父先子后。
		{table: "bobbin_grades", collect: u.collectBobbinGrades},
		// 告警不引用业务父行，排在最后即可（ADR-16 / CTR-062）。
		{table: "alarms", collect: u.collectAlarms},
	}
}

// CollectPending 收集待同步记录，按外键依赖顺序排列。
// 跳过已达重试上限的记录。
func (u *Uploader) CollectPending(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	entries := make([]models.UploadEntry, 0, limit)

	for _, entity := range u.collectors() {
		remaining := limit - len(entries)
		if remaining <= 0 {
			break
		}

		batch, err := entity.collect(ctx, remaining)
		if err != nil {
			return nil, err
		}
		entries = append(entries, batch...)
	}

	return entries, nil
}

// collectLots 查询待同步批次
func (u *Uploader) collectLots(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Lot.Query().
		Where(
			lot.SyncStatusEQ(lot.SyncStatusPending),
			lot.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(lot.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query lots: %w", err)
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, lotToEntry(r))
	}
	return out, nil
}

// collectDoffings 查询待同步落纱记录。
//
// Center 已实现接收（handleCreate 的 "doffings" 分支 + upsertDoffing），
// 故已加入 collectors()。
//
// 载荷必须带 lot_number：Center 按业务编号解引用父批次，不采信载荷里的
// lot_id（那是 Edge 本地 UUID，认领后可能与 Center 行不同）。
//
// 同时必须带上落纱的状态流转字段（bobbin_number / actual_weight / grade /
// cancel_reason / confirmed_at / doffing_time）—— 这些是落纱过程写下的业务数据，
// Center 的 upsertDoffing 会逐个读取。其中 bobbin_number / actual_weight /
// grade / cancel_reason / confirmed_at 由 ConfirmDoffing / CancelDoffing 写入；
// doffing_time 则在 CreateDoffing 建行时就已写定（service/doffing.go 显式
// SetDoffingTime(time.Now())，schema 内另有 Default(time.Now) 兜底），
// 不是状态流转的产物。
//
// 只发 status 会让 Center 落下一排「已确认但无重量、无丝锭编号、无确认时间」
// 的空壳行。
func (u *Uploader) collectDoffings(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Doffing.Query().
		Where(
			doffing.SyncStatusEQ(doffing.SyncStatusPending),
			doffing.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(doffing.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query doffings: %w", err)
	}

	// 收集本批涉及的批次 ID，批量查出业务编号
	doffingLotIDs := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		doffingLotIDs = append(doffingLotIDs, r.LotID)
	}
	lotNumbers, err := u.lotNumbersFor(ctx, doffingLotIDs)
	if err != nil {
		return nil, err
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		data := map[string]interface{}{
			"id":                r.ID.String(),
			"lot_id":            r.LotID.String(),
			"lot_number":        lotNumbers[r.LotID],
			"spinning_line_id":  r.SpinningLineID.String(),
			"spinning_position": r.SpinningPosition,
			"status":            string(r.Status),
			// doffing_time 非 Optional（schema 内 Default(time.Now)），Edge 侧
			// 恒有值，且是落纱操作的历史事实，无条件带上。
			"doffing_time": r.DoffingTime,
		}
		// 其余可选字段只在有值时才进载荷。
		//
		// 这是 Task 3 为丝饼 grade/tare_weight 立下的规则，理由相同：
		// 它们都是 Optional() 列（可空），而 Center 的 getXPtr 是「键存在即取
		// 指针」—— 键在而值为 0.0 / "" 时 Center 会照写 0.0 / ''，把「尚未确认」
		// 写成「确认了但重量为 0 / 编号为空 / 等级为空」，是不可逆的脏数据。
		// 键缺席则 Center 的 SetNillable* 成为 no-op，新建时留 NULL。
		//
		// 各字段的 Edge 侧写入者（载荷必须覆盖它们，否则 Center 收到的是空壳）：
		//   - CreateDoffing：OperatorID
		//   - ConfirmDoffing：ActualWeight / BobbinNumber / ConfirmedAt / Grade
		//   - CancelDoffing：CancelReason
		// （internal/service/doffing.go:80-89 / :176-188 / :211-217）
		if r.OperatorID != uuid.Nil {
			data["operator_id"] = r.OperatorID.String()
		}
		if r.BobbinNumber != "" {
			data["bobbin_number"] = r.BobbinNumber
		}
		if r.ActualWeight != 0 {
			data["actual_weight"] = r.ActualWeight
		}
		if r.Grade != "" {
			data["grade"] = r.Grade
		}
		if r.CancelReason != "" {
			data["cancel_reason"] = r.CancelReason
		}
		if !r.ConfirmedAt.IsZero() {
			data["confirmed_at"] = r.ConfirmedAt
		}

		out = append(out, models.UploadEntry{
			Table:     "doffings",
			Operation: "create",
			ID:        r.ID,
			Data:      data,
			CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// lotNumbersFor 批量查出给定记录的父批次业务编号。
// Center 靠 lot_number 解引用父行（载荷里的 lot_id 是 Edge 本地 UUID）。
// 查不到的批次返回空串，由 Center 拒绝该条并计重试 —— 不在此静默跳过。
func (u *Uploader) lotNumbersFor(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	uniq := make(map[uuid.UUID]struct{}, len(ids))
	list := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := uniq[id]; ok {
			continue
		}
		uniq[id] = struct{}{}
		list = append(list, id)
	}
	out := make(map[uuid.UUID]string, len(list))
	if len(list) == 0 {
		return out, nil
	}
	lots, err := u.client.Lot.Query().Where(lot.IDIn(list...)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query parent lots: %w", err)
	}
	for _, l := range lots {
		out[l.ID] = l.LotNumber
	}
	return out, nil
}

// collectBobbinGrades 查询待同步质检记录。
//
// 质检记录只增不改（每次质检新增一条），故上传语义天然是 create，
// 无需 upsert 与字段认领。
//
// 载荷必须带 bobbin_number：BobbinGrade 本地表没有该字段，它是 Edge 侧为让
// Center 定位父丝饼行而附加的（与 lot 同理，两端 UUID 不同）。
func (u *Uploader) collectBobbinGrades(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.BobbinGrade.Query().
		Where(
			bobbingrade.SyncStatusEQ(bobbingrade.SyncStatusPending),
			bobbingrade.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(bobbingrade.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query bobbin_grades: %w", err)
	}

	// 收集本批涉及的丝饼 ID，批量查出业务编号（载荷里不能没有它）
	parentIDs := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		parentIDs = append(parentIDs, r.BobbinID)
	}
	bobbinNumbers, err := u.bobbinNumbersFor(ctx, parentIDs)
	if err != nil {
		return nil, err
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		data := map[string]interface{}{
			"id":            r.ID.String(),
			"bobbin_id":     r.BobbinID.String(),
			"bobbin_number": bobbinNumbers[r.BobbinID],
			"grade":         r.Grade,
			// inspected_at 在 schema 中非 Optional（Default(time.Now)），
			// Edge 侧恒有值，无条件带上。
			"inspected_at": r.InspectedAt,
		}
		// 可选字段只在有值时才进载荷：Center 的 getStringPtr 是「键存在即取
		// 指针」，键在而值为空串时 Center 会照写空串，把「未指定」写成
		// 「指定了空值」。
		if r.InspectorID != uuid.Nil {
			data["inspector_id"] = r.InspectorID.String()
		}
		if r.DefectReason != "" {
			data["defect_reason"] = r.DefectReason
		}
		// is_qualified 是三态：nil 表示质检员未陈述结论，此时整键缺席。
		//
		// 注意此处不受编译器保护：把 nil 指针写进 map[string]interface{} 是
		// 合法编译，只会静默发出 "is_qualified": null。带上显式 null 会让
		// 「未陈述」在传输层呈现为一个值；今日 Center 的 getBoolPtr 恰好把它
		// 读成 nil，但那是巧合——一旦 Center 改成按「键存在」解释载荷，
		// 显式 null 就会被读成 false，把「未陈述」写成「不合格」，而该表只增
		// 不改。故这里必须整键缺席，由 TestBobbinGradePayload_IsQualifiedOmitted
		// _WhenUnstated 钉住。
		if r.IsQualified != nil {
			data["is_qualified"] = *r.IsQualified
		}
		// 评分与质检项明细：JSONB 列且可空，非空时才带键。
		//
		// 与 is_qualified 同理，空 map 也要整键缺席 —— Center 若按「键存在即
		// 写入」处理，{} 会让「未录入」在 Center 变成「录入了一个空对象」，
		// 报表按项展开时无从区分。
		if len(r.Scores) > 0 {
			data["scores"] = r.Scores
		}
		if len(r.InspectionDetails) > 0 {
			data["inspection_details"] = r.InspectionDetails
		}
		// final_score 的本地字段是非指针 float64（schema 只写了 Optional()，
		// 没加 Nillable()），「未录入」与「0 分」在 Go 侧无法区分。百分制下
		// 0 分不是有意义的结果，故按 > 0 判定为「有值」；值为 0 时整键缺席，
		// 让 Center 的该列保持 NULL 而不是落一个假的 0 分。
		if r.FinalScore > 0 {
			data["final_score"] = r.FinalScore
		}
		out = append(out, models.UploadEntry{
			Table:     "bobbin_grades",
			Operation: "create",
			ID:        r.ID,
			Data:      data,
			CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// collectAlarms 收集待同步的告警记录（ADR-16 / CTR-062）。
//
// 告警没有跨端父引用，载荷直接带全部字段；解除（resolved）同样通过
// upsert 推送，Center 按 id 更新既有行。
func (u *Uploader) collectAlarms(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Alarm.Query().
		Where(
			alarm.SyncStatusEQ(alarm.SyncStatusPending),
			alarm.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(alarm.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query alarms: %w", err)
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		data := map[string]interface{}{
			"id":        r.ID.String(),
			"rule_code": r.RuleCode,
			"device":    r.Device,
			"point":     r.Point,
			"level":     string(r.Level),
			"status":    string(r.Status),
			"fired_at":  r.FiredAt,
		}
		if r.Message != "" {
			data["message"] = r.Message
		}
		if r.Value != "" {
			data["value"] = r.Value
		}
		if !r.ResolvedAt.IsZero() {
			data["resolved_at"] = r.ResolvedAt
		}
		out = append(out, models.UploadEntry{
			Table:     "alarms",
			Operation: "create",
			ID:        r.ID,
			Data:      data,
			CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// bobbinNumbersFor 批量查出给定丝饼的业务编号。
// BobbinGrade 本地表没有 bobbin_number 字段，Center 需要它来定位父丝饼行
// （两端 UUID 不同，与 lot 同理）。查不到的丝饼返回空串，由 Center 拒绝该条
// 并计重试 —— 不在此静默跳过。
// palletCodesFor 批量查托盘编号。语义与 bobbinNumbersFor 一致：
// 两端主键不同，Center 只能按业务编号解引用。查不到的返回空串。
func (u *Uploader) palletCodesFor(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	uniq := make(map[uuid.UUID]struct{}, len(ids))
	list := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := uniq[id]; ok {
			continue
		}
		uniq[id] = struct{}{}
		list = append(list, id)
	}
	out := make(map[uuid.UUID]string, len(list))
	if len(list) == 0 {
		return out, nil
	}
	rows, err := u.client.Pallet.Query().Where(pallet.IDIn(list...)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query parent pallets: %w", err)
	}
	for _, r := range rows {
		out[r.ID] = r.PalletCode
	}
	return out, nil
}

// barrelNumbersFor 批量查桶编号。语义与 palletCodesFor 一致：
// 两端主键不同，Center 只能按业务编号解引用。查不到的返回空串。
func (u *Uploader) barrelNumbersFor(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	uniq := make(map[uuid.UUID]struct{}, len(ids))
	list := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := uniq[id]; ok {
			continue
		}
		uniq[id] = struct{}{}
		list = append(list, id)
	}
	out := make(map[uuid.UUID]string, len(list))
	if len(list) == 0 {
		return out, nil
	}
	rows, err := u.client.Barrel.Query().Where(barrel.IDIn(list...)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query parent barrels: %w", err)
	}
	for _, r := range rows {
		out[r.ID] = r.BarrelNumber
	}
	return out, nil
}

// cartonNumbersFor 批量查纸箱编号。语义与 palletCodesFor 一致。
func (u *Uploader) cartonNumbersFor(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	uniq := make(map[uuid.UUID]struct{}, len(ids))
	list := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := uniq[id]; ok {
			continue
		}
		uniq[id] = struct{}{}
		list = append(list, id)
	}
	out := make(map[uuid.UUID]string, len(list))
	if len(list) == 0 {
		return out, nil
	}
	rows, err := u.client.Carton.Query().Where(carton.IDIn(list...)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query parent cartons: %w", err)
	}
	for _, r := range rows {
		out[r.ID] = r.CartonNumber
	}
	return out, nil
}

func (u *Uploader) bobbinNumbersFor(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	uniq := make(map[uuid.UUID]struct{}, len(ids))
	list := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := uniq[id]; ok {
			continue
		}
		uniq[id] = struct{}{}
		list = append(list, id)
	}
	out := make(map[uuid.UUID]string, len(list))
	if len(list) == 0 {
		return out, nil
	}
	rows, err := u.client.Bobbin.Query().Where(bobbin.IDIn(list...)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query parent bobbins: %w", err)
	}
	for _, r := range rows {
		out[r.ID] = r.BobbinNumber
	}
	return out, nil
}

// collectBarrels 查询待同步落纱桶。
//
// 当前未被 collectors() 调用，理由同 collectDoffings：Center 的 handleCreate
// 尚未支持 barrels。作为重新接入的脚手架保留，待 Center 侧补上 "barrels"
// 分支后再加回 collectors()。
func (u *Uploader) collectBarrels(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Barrel.Query().
		Where(
			barrel.SyncStatusEQ(barrel.SyncStatusPending),
			barrel.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(barrel.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query barrels: %w", err)
	}

	out := make([]models.UploadEntry, 0, len(rows))

	// Center 按 lot_number 解引用父批次，不采信 Edge 本地 UUID ——
	// 与 collectPallets 同理，本批涉及的批次一次查完。
	lotIDs := make([]uuid.UUID, 0, len(rows))
	seenLot := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if _, ok := seenLot[r.LotID]; !ok {
			seenLot[r.LotID] = struct{}{}
			lotIDs = append(lotIDs, r.LotID)
		}
	}
	lotNumbers, err := u.lotNumbersFor(ctx, lotIDs)
	if err != nil {
		return nil, err
	}

	for _, r := range rows {
		out = append(out, models.UploadEntry{
			Table:     "barrels",
			Operation: "create",
			ID:        r.ID,
			Data: map[string]interface{}{
				"id":            r.ID.String(),
				"barrel_number": r.BarrelNumber,
				"lot_id":        r.LotID.String(),
				"lot_number":    lotNumbers[r.LotID],
				"capacity":      r.Capacity,
				"current_count": r.CurrentCount,
				"status":        string(r.Status),
			},
			CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// collectPallets 查询待同步托盘。
//
// 必须在 bobbins 之前上传：bobbin 载荷里的 pallet_code 是外键解引用依据，
// 托盘先到 Center 才能让丝锭挂上去；否则丝锭会因「父托盘不存在」计重试。
func (u *Uploader) collectPallets(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Pallet.Query().
		Where(
			pallet.SyncStatusEQ(pallet.SyncStatusPending),
			pallet.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(pallet.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query pallets: %w", err)
	}

	// 收集本批涉及的批次 ID，批量查出业务编号供 Center 解引用。
	lotIDs := make([]uuid.UUID, 0, len(rows))
	seen := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if _, ok := seen[r.LotID]; !ok {
			seen[r.LotID] = struct{}{}
			lotIDs = append(lotIDs, r.LotID)
		}
	}
	lotNumbers, err := u.lotNumbersFor(ctx, lotIDs)
	if err != nil {
		return nil, err
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		data := map[string]interface{}{
			"id":            r.ID.String(),
			"pallet_code":   r.PalletCode,
			"lot_id":        r.LotID.String(),
			"lot_number":    lotNumbers[r.LotID],
			"level":         r.Level,
			"pallet_type":   string(r.PalletType),
			"bobbins_count": r.BobbinsCount,
			"cartons_count": r.CartonsCount,
			"status":        string(r.Status),
			"printed":       r.Printed,
		}
		// 可选字段只在有值时才进载荷：Center 的 getFloatPtr 是「键存在即取
		// 指针」，键在而值为 0 会被写成 0 而非 NULL。三层重量与完成时间在
		// schema 里都可空，「未称重」与「称得 0 kg」必须区分开。
		if r.GrossWeight != 0 {
			data["gross_weight"] = r.GrossWeight
		}
		if r.TareWeight != 0 {
			data["tare_weight"] = r.TareWeight
		}
		if r.NetWeight != 0 {
			data["net_weight"] = r.NetWeight
		}
		if r.PrintedAt.IsZero() == false {
			data["printed_at"] = r.PrintedAt
		}
		if r.CompletedAt.IsZero() == false {
			data["completed_at"] = r.CompletedAt
		}
		// palletizer_id 同一性质：未指定码垛机时不进载荷，Center 保留 NULL。
		if r.PalletizerID != uuid.Nil {
			data["palletizer_id"] = r.PalletizerID.String()
		}

		out = append(out, models.UploadEntry{
			Table:     "pallets",
			Operation: "create",
			ID:        r.ID,
			Data:      data,
			CreatedAt: r.CreatedAt,
		})
	}

	return out, nil
}

// collectCartons 查询待同步纸箱。
//
// 必须在 bobbins 之前上传：bobbin 载荷里的 carton_number 是解引用依据。
func (u *Uploader) collectCartons(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Carton.Query().
		Where(
			carton.SyncStatusEQ(carton.SyncStatusPending),
			carton.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(carton.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query cartons: %w", err)
	}

	// 批次编号供 Center 解引用；纸箱的 lot_id 是可空的，跳过零值。
	lotIDs := make([]uuid.UUID, 0, len(rows))
	seenLot := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if r.LotID == uuid.Nil {
			continue
		}
		if _, ok := seenLot[r.LotID]; ok {
			continue
		}
		seenLot[r.LotID] = struct{}{}
		lotIDs = append(lotIDs, r.LotID)
	}
	lotNumbers, err := u.lotNumbersFor(ctx, lotIDs)
	if err != nil {
		return nil, err
	}

	// 已码垛到托盘的纸箱需要带 pallet_code，供 Center 解引用。
	palletIDsForCartons := make([]uuid.UUID, 0, len(rows))
	seenPalletC := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if r.PalletID == uuid.Nil {
			continue
		}
		if _, ok := seenPalletC[r.PalletID]; ok {
			continue
		}
		seenPalletC[r.PalletID] = struct{}{}
		palletIDsForCartons = append(palletIDsForCartons, r.PalletID)
	}
	palletCodes, err := u.palletCodesFor(ctx, palletIDsForCartons)
	if err != nil {
		return nil, err
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		data := map[string]interface{}{
			"id":            r.ID.String(),
			"carton_number": r.CartonNumber,
			"bobbin_count":  r.BobbinCount,
			"capacity":      r.Capacity,
			"status":        string(r.Status),
			"label_printed": r.LabelPrinted,
		}
		if r.LotID != uuid.Nil {
			data["lot_id"] = r.LotID.String()
			data["lot_number"] = lotNumbers[r.LotID]
		}
		if r.PalletID != uuid.Nil {
			data["pallet_id"] = r.PalletID.String()
			if code, ok := palletCodes[r.PalletID]; ok && code != "" {
				data["pallet_code"] = code
			}
		}
		// 可选字段只在有值时才进载荷：Center 端的 getXxxPtr 是「键存在即取指针」，
		// 键在而值为零会被写成零值而非 NULL。
		if r.TotalWeight != 0 {
			data["total_weight"] = r.TotalWeight
		}
		if !r.PrintedAt.IsZero() {
			data["printed_at"] = r.PrintedAt
		}
		if !r.PackedAt.IsZero() {
			data["packed_at"] = r.PackedAt
		}

		out = append(out, models.UploadEntry{
			Table:     "cartons",
			Operation: "create",
			ID:        r.ID,
			Data:      data,
			CreatedAt: r.CreatedAt,
		})
	}

	return out, nil
}

// collectModules 查询待同步吊车。
//
// 吊车引用两个桶，故排在 barrels 之后。桶按业务编号解引用（barrel1_number /
// barrel2_number）：两端主键不同，Center 不采信 UUID。
func (u *Uploader) collectModules(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Module.Query().
		Where(
			module.SyncStatusEQ(module.SyncStatusPending),
			module.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(module.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query modules: %w", err)
	}

	barrelIDs := make([]uuid.UUID, 0, len(rows)*2)
	seen := make(map[uuid.UUID]struct{}, len(rows)*2)
	for _, r := range rows {
		for _, id := range []uuid.UUID{r.Barrel1ID, r.Barrel2ID} {
			if id == uuid.Nil {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			barrelIDs = append(barrelIDs, id)
		}
	}
	barrelNumbers, err := u.barrelNumbersFor(ctx, barrelIDs)
	if err != nil {
		return nil, err
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		data := map[string]interface{}{
			"id":               r.ID.String(),
			"module_number":    r.ModuleNumber,
			"status":           string(r.Status),
			"rfid":             r.Rfid,
			"current_location": r.CurrentLocation,
		}
		// 挂位为空时不带该键，Center 保留 NULL。
		if r.Barrel1ID != uuid.Nil {
			data["barrel1_id"] = r.Barrel1ID.String()
			if number, ok := barrelNumbers[r.Barrel1ID]; ok && number != "" {
				data["barrel1_number"] = number
			}
		}
		if r.Barrel2ID != uuid.Nil {
			data["barrel2_id"] = r.Barrel2ID.String()
			if number, ok := barrelNumbers[r.Barrel2ID]; ok && number != "" {
				data["barrel2_number"] = number
			}
		}

		out = append(out, models.UploadEntry{
			Table:     "modules",
			Operation: "create",
			ID:        r.ID,
			Data:      data,
			CreatedAt: r.CreatedAt,
		})
	}

	return out, nil
}

// BobbinQuery 查询待同步丝饼（独立方法便于测试与复用）
func (u *Uploader) BobbinQuery(ctx context.Context, limit int) ([]models.UploadEntry, error) {
	rows, err := u.client.Bobbin.Query().
		Where(
			bobbin.SyncStatusEQ(bobbin.SyncStatusPending),
			bobbin.SyncRetryCountLT(maxRetryCount),
		).
		Order(ent.Asc(bobbin.FieldCreatedAt)).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query bobbins: %w", err)
	}

	// 收集本批涉及的 lot ID，一次性查出业务编号，
	// 供 Center 按编号解引用父行（载荷里的 lot_id 是 Edge 本地 UUID，
	// Center 认领后 ID 可能不同，故必须带上编号）。
	lotIDs := make([]uuid.UUID, 0, len(rows))
	seen := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if _, ok := seen[r.LotID]; !ok {
			seen[r.LotID] = struct{}{}
			lotIDs = append(lotIDs, r.LotID)
		}
	}
	lotNumbers, err := u.lotNumbersFor(ctx, lotIDs)
	if err != nil {
		return nil, err
	}

	// 已上托盘的丝锭还需要托盘编号：Center 按 pallet_code 解引用，
	// 与 lot_number 同理 —— 载荷里的 pallet_id 是 Edge 本地 UUID。
	palletIDs := make([]uuid.UUID, 0, len(rows))
	seenPallet := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if r.PalletID == uuid.Nil {
			continue
		}
		if _, ok := seenPallet[r.PalletID]; ok {
			continue
		}
		seenPallet[r.PalletID] = struct{}{}
		palletIDs = append(palletIDs, r.PalletID)
	}
	palletCodes, err := u.palletCodesFor(ctx, palletIDs)
	if err != nil {
		return nil, err
	}

	// 已装桶的丝锭同理：Center 按 barrel_number 解引用。
	barrelIDs := make([]uuid.UUID, 0, len(rows))
	seenBarrel := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if r.BarrelID == uuid.Nil {
			continue
		}
		if _, ok := seenBarrel[r.BarrelID]; ok {
			continue
		}
		seenBarrel[r.BarrelID] = struct{}{}
		barrelIDs = append(barrelIDs, r.BarrelID)
	}
	barrelNumbers, err := u.barrelNumbersFor(ctx, barrelIDs)
	if err != nil {
		return nil, err
	}

	// 已装箱的丝锭同理：Center 按 carton_number 解引用。
	cartonIDs := make([]uuid.UUID, 0, len(rows))
	seenCarton := make(map[uuid.UUID]struct{}, len(rows))
	for _, r := range rows {
		if r.CartonID == uuid.Nil {
			continue
		}
		if _, ok := seenCarton[r.CartonID]; ok {
			continue
		}
		seenCarton[r.CartonID] = struct{}{}
		cartonIDs = append(cartonIDs, r.CartonID)
	}
	cartonNumbers, err := u.cartonNumbersFor(ctx, cartonIDs)
	if err != nil {
		return nil, err
	}

	out := make([]models.UploadEntry, 0, len(rows))
	for _, r := range rows {
		// 父批次查不到时为空串，仍照常上传：Center 解引用时会拒绝该条
		// 并计入重试，这是预期行为，不在此静默跳过。
		lotNumber := lotNumbers[r.LotID]

		data := map[string]interface{}{
			"id":                r.ID.String(),
			"bobbin_number":     r.BobbinNumber,
			"lot_id":            r.LotID.String(),
			"spinning_position": r.SpinningPosition,
			"gross_weight":      r.GrossWeight,
			"net_weight":        r.NetWeight,
			"status":            string(r.Status),
			"label_printed":     r.LabelPrinted,
			"lot_number":        lotNumber, // 父行业务编号，供 Center 解引用
		}
		// tare_weight 与 grade 只在有值时才进载荷。
		//
		// Center 的 getFloatPtr / getStringPtr（handler.go:300-307 / 268-275）
		// 是「键存在即取指针」：键在而值为 0.0 / "" 时返回的是指向 0.0 / ""
		// 的非 nil 指针，Center 会照写 0.0 / ''。而两字段在 schema 里都是
		// Optional()，即列可空 —— 键缺席才写 NULL。
		// 「尚未称重/质检」与「称重为 0 / 质检为空串」是两回事，
		// 无条件带上会把前者写成后者，是不可逆的脏数据。
		if r.TareWeight != 0 {
			data["tare_weight"] = r.TareWeight
		}
		if r.Grade != "" {
			data["grade"] = r.Grade
		}
		if r.BarrelID != uuid.Nil {
			data["barrel_id"] = r.BarrelID.String()
			// 与 pallet_code 同理：Center 只按业务编号解引用，barrel_id 是
			// Edge 本地 UUID。载荷里两个键都带，Center 只认编号。
			if number, ok := barrelNumbers[r.BarrelID]; ok && number != "" {
				data["barrel_number"] = number
			}
		}
		if r.BarrelPosition != 0 {
			data["barrel_position"] = r.BarrelPosition
		}
		if r.CartonID != uuid.Nil {
			data["carton_id"] = r.CartonID.String()
			if number, ok := cartonNumbers[r.CartonID]; ok && number != "" {
				data["carton_number"] = number
			}
		}
		// pallet_id 是 Edge 本地 UUID，Center 不采信 —— 与 lot_id 同理，
		// 跨端主键不保证一致。因此额外带 pallet_code 供 Center 解引用；
		// 丝锭尚未上托盘时两键都不出现。
		if r.PalletID != uuid.Nil {
			data["pallet_id"] = r.PalletID.String()
			if code, ok := palletCodes[r.PalletID]; ok && code != "" {
				data["pallet_code"] = code
			}
		}
		out = append(out, models.UploadEntry{
			Table:     "bobbins",
			Operation: "create",
			ID:        r.ID,
			Data:      data,
			CreatedAt: r.CreatedAt,
		})
	}

	return out, nil
}

// lotToEntry 把批次记录转为上传条目
func lotToEntry(r *ent.Lot) models.UploadEntry {
	data := map[string]interface{}{
		"id":               r.ID.String(),
		"lot_number":       r.LotNumber,
		"product_type":     string(r.ProductType),
		"planned_quantity": r.PlannedQuantity,
		"actual_quantity":  r.ActualQuantity,
		"status":           string(r.Status),
	}
	if r.PlcLotNumber != "" {
		data["plc_lot_number"] = r.PlcLotNumber
	}
	if r.OrderCode != "" {
		data["order_code"] = r.OrderCode
	}
	if r.ProductSpec != "" {
		data["product_spec"] = r.ProductSpec
	}
	if r.SourceLotNumber != "" {
		data["source_lot_number"] = r.SourceLotNumber
	}
	if !r.StartTime.IsZero() {
		data["start_time"] = r.StartTime
	}
	if !r.EndTime.IsZero() {
		data["end_time"] = r.EndTime
	}

	return models.UploadEntry{
		Table:     "lots",
		Operation: "create",
		ID:        r.ID,
		Data:      data,
		CreatedAt: r.CreatedAt,
	}
}

// ErrUploadInProgress 表示已有一次上传在飞行，本次调用被跳过。
//
// 调用方应把它当作「稍后再试」而非失败：被跳过的记录仍是 pending，
// 下一次触发会重新采集。
var ErrUploadInProgress = errors.New("upload already in progress")

// Upload 执行一次上传：收集、发送、按响应逐条更新本地同步状态。
//
// 同一时刻只允许一次上传在飞行；重入时立即返回 ErrUploadInProgress，
// 不排队等待（理由见 uploadMu 字段注释）。
func (u *Uploader) Upload(ctx context.Context) (*models.UploadResponse, error) {
	if !u.uploadMu.TryLock() {
		return nil, ErrUploadInProgress
	}
	defer u.uploadMu.Unlock()

	// 无条件整理超限记录，不依赖「本批有重试项」这一前提。
	//
	// markRetried 末尾也会调 markExhausted，但那条路径要求本批**存在**重试项：
	// 批次为空会在此前的早退处返回，整批成功则走 markSynced，两条路都不经过它。
	// 于是一条 pending 且 retry_count 已达上限的行可能永远翻不到 failed ——
	// 采集器的 SyncRetryCountLT(上限) 把它挡在门外，它又不在 failed，
	// 调度器每 tick 拿到空批次，记录永久卡在 pending 且无人可见 ——
	// 正是 markExhausted 自身注释要防的那个洞。
	//
	// 代价：每次 Upload 五条命中 0 行的本地 UPDATE。空批次路径本无 HTTP 往返，
	// 此时这是全部开销；有批次时相对一次往返可忽略。
	if err := u.markExhausted(ctx); err != nil {
		log.Printf("⚠️  整理超限记录出错: %v", err)
	}

	entries, err := u.CollectPending(ctx, uploadBatchSize)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return &models.UploadResponse{}, nil
	}

	payload := &models.UploadRequest{
		EdgeID:  u.edgeID,
		Entries: entries,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal upload request: %w", err)
	}

	// 必须用 :code 寻址 —— Center 的 authenticateEdge 拿 c.Param("code")
	// 与 token 里的 DeviceID 比对，路径缺段会被判为「凭证与请求设备不符」。
	// edgeID 来自 EDGE_ID 环境变量，转义后再拼路径，避免其中的 / ? # 等
	// 字符破坏路径或注入额外查询参数。
	uploadURL := fmt.Sprintf("%s/v1/edges/%s/upload", u.centerURL, url.PathEscape(u.edgeID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+u.token)

	resp, err := u.http.Do(httpReq)
	if err != nil {
		// 网络故障：结果未知，整批计入重试，下轮再传
		if markErr := u.markRetried(ctx, perTableIDs(entries)); markErr != nil {
			log.Printf("⚠️  累加重试计数出错: %v", markErr)
		}
		return nil, fmt.Errorf("post upload: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	// 凭证类失败（401 未提供/无效 token、403 未注册或设备不符）不计入重试。
	//
	// 这类失败重发同样的请求必然同样失败，与记录本身无关 —— 若计入
	// retry_count，默认 5m 间隔下约 25 分钟后所有 pending 记录都会被
	// markExhausted 标记为 failed，而本仓库没有回收路径，等于数据丢失。
	// 保持 pending 则配置修好后可继续同步。
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("upload unauthorized: status=%d body=%s（凭证或设备注册问题，不计入重试）",
			resp.StatusCode, string(respBody))
	}

	if resp.StatusCode != http.StatusOK {
		if markErr := u.markRetried(ctx, perTableIDs(entries)); markErr != nil {
			log.Printf("⚠️  累加重试计数出错: %v", markErr)
		}
		return nil, fmt.Errorf("upload rejected: status=%d body=%s", resp.StatusCode, string(respBody))
	}

	var parsed struct {
		Code int                   `json:"code"`
		Data models.UploadResponse `json:"data"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		// 响应体不可解析 = 结果未知。同样计入重试，否则这些记录会以
		// retry_count 恒为 0 的状态无限重试，永远到不了 failed。
		if markErr := u.markRetried(ctx, perTableIDs(entries)); markErr != nil {
			log.Printf("⚠️  累加重试计数出错: %v", markErr)
		}
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}

	if err := u.applyOutcome(ctx, entries, &parsed.Data); err != nil {
		log.Printf("⚠️  更新同步状态出错: %v", err)
	}

	return &parsed.Data, nil
}

// applyOutcome 按响应标注本地状态：确认应用成功的标记 synced，其余累加重试计数。
func (u *Uploader) applyOutcome(ctx context.Context, entries []models.UploadEntry, resp *models.UploadResponse) error {
	mark := pendingMarkFrom(entries, resp)

	// perTableIDs 只在有记录时才建 key，因此非空即表示「有值」。
	var errs []error
	if len(mark.synced) > 0 {
		if err := u.markSynced(ctx, mark.synced); err != nil {
			errs = append(errs, fmt.Errorf("mark synced: %w", err))
		}
	}
	if len(mark.retried) > 0 {
		if err := u.markRetried(ctx, mark.retried); err != nil {
			errs = append(errs, fmt.Errorf("mark retried: %w", err))
		}
	}

	return errors.Join(errs...)
}

// pendingMark 一次上传后的本地状态标注（逐表聚合的记录 ID）
type pendingMark struct {
	synced  map[string][]uuid.UUID
	retried map[string][]uuid.UUID
}

// pendingMarkFrom 从 Center 的响应推导逐条标注。
//
// Center 的 HandleUpload 是逐条处理的：失败一条只累加 rejected 并继续
// （handler.go:87-95），因此 applied=2, rejected=1 是可达状态。
// 相应的错误串格式固定为 fmt.Sprintf("%s/%s: %v", entry.Table, entry.ID, err)
// （handler.go:90），即 "<table>/<uuid>: <message>"，据此可以逐条定位被拒记录。
//
// 被拒的记录只累加重试计数、不改状态，因而下轮仍会被收集重试；
// 只有确认应用的记录才标记 synced。
//
// 任何对不上的情形都退化为「整批计重试」：计数不相符、无法解析错误串、
// 解析出的 ID 数与 rejected 不符、或错误串指向本批之外的记录。
// 这是安全的 —— Center 的 create* 先查存在再写入（handler.go:144-151），
// 重发是空操作而非重复插入。多传一轮的代价是一次往返，
// 猜错 synced 的代价是记录被静默丢弃。
func pendingMarkFrom(entries []models.UploadEntry, resp *models.UploadResponse) pendingMark {
	retryAll := func(reason string) pendingMark {
		log.Printf("⚠️  %s，保守处理：整批计入重试", reason)
		return pendingMark{retried: perTableIDs(entries)}
	}

	if resp.Applied+resp.Rejected != len(entries) {
		return retryAll(fmt.Sprintf("响应计数与本批不符（applied=%d rejected=%d 本批=%d）",
			resp.Applied, resp.Rejected, len(entries)))
	}

	if resp.Rejected == 0 {
		return pendingMark{synced: perTableIDs(entries)}
	}

	rejectedIDs, ok := parseRejectedIDs(resp.Errors)
	if !ok || len(rejectedIDs) != resp.Rejected {
		return retryAll(fmt.Sprintf("无法从响应中定位被拒记录（rejected=%d errors=%d）",
			resp.Rejected, len(resp.Errors)))
	}

	batchIDs := make(map[uuid.UUID]struct{}, len(entries))
	for _, e := range entries {
		batchIDs[e.ID] = struct{}{}
	}
	for id := range rejectedIDs {
		if _, inBatch := batchIDs[id]; !inBatch {
			return retryAll(fmt.Sprintf("错误串指向本批之外的记录 %s", id))
		}
	}

	mark := pendingMark{
		synced:  make(map[string][]uuid.UUID, len(entries)),
		retried: make(map[string][]uuid.UUID, len(resp.Errors)),
	}
	for _, e := range entries {
		if _, rejected := rejectedIDs[e.ID]; rejected {
			mark.retried[e.Table] = append(mark.retried[e.Table], e.ID)
			continue
		}
		mark.synced[e.Table] = append(mark.synced[e.Table], e.ID)
	}

	return mark
}

// parseRejectedIDs 从 Center 的错误串中解析被拒记录的 ID。
//
// 错误串形如 "<operation> <table>/<uuid>: <message>"，其中 operation 可为
// create/update/delete（handler.go 会带上操作名便于运维定位）。operation
// 前缀是可选的：老版本 Center 只有 "<table>/<uuid>: <message>"，两种都要认，
// 否则解析失败会退化成整批重试，把已成功应用的记录也累加重试次数。
// 只切第一个冒号 —— 错误消息本身可能含冒号（如 "invalid entry id: ..."），
// 一并匹配会解析失败。
// 表名需为小写字母，避免把 "invalid entry id" 这类无表名的消息误解析成 ID。
func parseRejectedIDs(errors []string) (map[uuid.UUID]struct{}, bool) {
	out := make(map[uuid.UUID]struct{}, len(errors))

	for _, msg := range errors {
		token, _, found := strings.Cut(msg, ":")
		if !found {
			return nil, false
		}

		// 取最后一个空白分隔字段，扔掉可能存在的 operation 前缀。
		// 表名不含空格，因此 "<table>/<uuid>" 一定落在末位。
		fields := strings.Fields(token)
		if len(fields) == 0 {
			return nil, false
		}
		token = fields[len(fields)-1]

		table, idStr, found := strings.Cut(token, "/")
		if !found || !isLowerASCII(table) {
			return nil, false
		}

		id, err := uuid.Parse(strings.TrimSpace(idStr))
		if err != nil {
			return nil, false
		}
		out[id] = struct{}{}
	}

	return out, true
}

// isLowerASCII 判断是否为非空的小写 ASCII 字母串
func isLowerASCII(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

// perTableIDs 按表名聚合记录 ID。
// 只产出有记录的键；每个键下的列表非空。
func perTableIDs(entries []models.UploadEntry) map[string][]uuid.UUID {
	out := make(map[string][]uuid.UUID)
	for _, e := range entries {
		out[e.Table] = append(out[e.Table], e.ID)
	}
	return out
}

// forEachTable 对 markableTables 中出现在 byTable 的表分别执行 fn
func (u *Uploader) forEachTable(
	ctx context.Context,
	byTable map[string][]uuid.UUID,
	fn func(ctx context.Context, table string, ids []uuid.UUID) error,
) error {
	for _, table := range markableTables {
		ids := byTable[table]
		if len(ids) == 0 {
			continue
		}
		if err := fn(ctx, table, ids); err != nil {
			return err
		}
	}
	return nil
}

// markSynced 把确认应用成功的记录标记为已同步
func (u *Uploader) markSynced(ctx context.Context, byTable map[string][]uuid.UUID) error {
	now := time.Now()

	return u.forEachTable(ctx, byTable, func(ctx context.Context, table string, ids []uuid.UUID) error {
		switch table {
		case "lots":
			return u.client.Lot.Update().
				Where(lot.IDIn(ids...)).
				SetSyncStatus(lot.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "doffings":
			return u.client.Doffing.Update().
				Where(doffing.IDIn(ids...)).
				SetSyncStatus(doffing.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "barrels":
			return u.client.Barrel.Update().
				Where(barrel.IDIn(ids...)).
				SetSyncStatus(barrel.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "pallets":
			return u.client.Pallet.Update().
				Where(pallet.IDIn(ids...)).
				SetSyncStatus(pallet.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "cartons":
			return u.client.Carton.Update().
				Where(carton.IDIn(ids...)).
				SetSyncStatus(carton.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "modules":
			return u.client.Module.Update().
				Where(module.IDIn(ids...)).
				SetSyncStatus(module.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "bobbins":
			return u.client.Bobbin.Update().
				Where(bobbin.IDIn(ids...)).
				SetSyncStatus(bobbin.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "bobbin_grades":
			return u.client.BobbinGrade.Update().
				Where(bobbingrade.IDIn(ids...)).
				SetSyncStatus(bobbingrade.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		case "alarms":
			return u.client.Alarm.Update().
				Where(alarm.IDIn(ids...)).
				SetSyncStatus(alarm.SyncStatusSynced).
				SetSyncedAt(now).
				Exec(ctx)
		}
		return nil
	})
}

// markRetried 累加重试计数，并在达上限时标记为 failed。
//
// 不改变 sync_status —— 记录保持 pending，下轮仍会被收集，
// 直到 markExhausted 把它标记为 failed。
func (u *Uploader) markRetried(ctx context.Context, byTable map[string][]uuid.UUID) error {
	err := u.forEachTable(ctx, byTable, func(ctx context.Context, table string, ids []uuid.UUID) error {
		switch table {
		case "lots":
			return u.client.Lot.Update().Where(lot.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "doffings":
			return u.client.Doffing.Update().Where(doffing.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "barrels":
			return u.client.Barrel.Update().Where(barrel.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "pallets":
			return u.client.Pallet.Update().Where(pallet.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "cartons":
			return u.client.Carton.Update().Where(carton.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "modules":
			return u.client.Module.Update().Where(module.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "bobbins":
			return u.client.Bobbin.Update().Where(bobbin.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "bobbin_grades":
			return u.client.BobbinGrade.Update().Where(bobbingrade.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		case "alarms":
			return u.client.Alarm.Update().Where(alarm.IDIn(ids...)).AddSyncRetryCount(1).Exec(ctx)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// 达上限的记录标记为 failed，避免无限重试
	return u.markExhausted(ctx)
}

// markExhausted 把重试超限的 pending 记录标记为 failed，
// 避免它们被无限次重新收集。
//
// 覆盖 markableTables 中的全部五张表（而非仅当前被采集的几张）：不被采集的表
// 其 retry_count 不会增长，但历史上（或人工写入）已达上限的行仍需被翻成 failed，
// 否则会永远停在 pending 且无人可见。
func (u *Uploader) markExhausted(ctx context.Context) error {
	if _, err := u.client.Lot.Update().
		Where(
			lot.SyncRetryCountGTE(maxRetryCount),
			lot.SyncStatusEQ(lot.SyncStatusPending),
		).
		SetSyncStatus(lot.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.Doffing.Update().
		Where(
			doffing.SyncRetryCountGTE(maxRetryCount),
			doffing.SyncStatusEQ(doffing.SyncStatusPending),
		).
		SetSyncStatus(doffing.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.Barrel.Update().
		Where(
			barrel.SyncRetryCountGTE(maxRetryCount),
			barrel.SyncStatusEQ(barrel.SyncStatusPending),
		).
		SetSyncStatus(barrel.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.Pallet.Update().
		Where(
			pallet.SyncRetryCountGTE(maxRetryCount),
			pallet.SyncStatusEQ(pallet.SyncStatusPending),
		).
		SetSyncStatus(pallet.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.Carton.Update().
		Where(
			carton.SyncRetryCountGTE(maxRetryCount),
			carton.SyncStatusEQ(carton.SyncStatusPending),
		).
		SetSyncStatus(carton.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.Module.Update().
		Where(
			module.SyncRetryCountGTE(maxRetryCount),
			module.SyncStatusEQ(module.SyncStatusPending),
		).
		SetSyncStatus(module.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.Bobbin.Update().
		Where(
			bobbin.SyncRetryCountGTE(maxRetryCount),
			bobbin.SyncStatusEQ(bobbin.SyncStatusPending),
		).
		SetSyncStatus(bobbin.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.BobbinGrade.Update().
		Where(
			bobbingrade.SyncRetryCountGTE(maxRetryCount),
			bobbingrade.SyncStatusEQ(bobbingrade.SyncStatusPending),
		).
		SetSyncStatus(bobbingrade.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	if _, err := u.client.Alarm.Update().
		Where(
			alarm.SyncRetryCountGTE(maxRetryCount),
			alarm.SyncStatusEQ(alarm.SyncStatusPending),
		).
		SetSyncStatus(alarm.SyncStatusFailed).
		Save(ctx); err != nil {
		return err
	}

	return nil
}
