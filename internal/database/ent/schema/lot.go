package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// Lot holds the schema definition for the Lot entity.
// 批次表 - 生产批次管理
type Lot struct {
	ent.Schema
}

// Fields of the Lot.
func (Lot) Fields() []ent.Field {
	return []ent.Field{
		// 主键
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			StorageKey("id"),

		// 批次编号（唯一）
		field.String("lot_number").
			Unique().
			NotEmpty().
			MaxLen(50).
			Comment("批次编号，格式: {产品类型}-{年}-{计划号}-{批次号}"),

		// 关联边端设备
		field.UUID("edge_id", uuid.UUID{}).
			Optional().
			Comment("来源边端设备ID"),

		// PLC原始批号
		field.String("plc_lot_number").
			Optional().
			MaxLen(50).
			Comment("PLC原始批号"),

		// ERP订单编号（可选，用于ERP集成）
		field.String("order_code").
			Optional().
			MaxLen(50).
			Comment("ERP订单编号（可选）"),

		// 上游 POY 批次编号（CTR-015）。
		//
		// DTY 批次记录其消耗的 POY 原丝批次，形成「原丝 → 成品」的追溯链。
		// 用批次编号而不是外键：Edge 与 Center 的主键不保证一致，且现场
		// 投料单上写的就是批次号；按编号关联不需要额外的跨端 ID 映射。
		// 非 DTY 批次或未记录投料时为 NULL。
		field.String("source_lot_number").
			Optional().
			MaxLen(50).
			Comment("上游 POY 批次编号（DTY 追溯）"),

		// 产品信息
		field.Enum("product_type").
			Values("FDY", "POY", "DTY").
			Comment("产品类型"),

		field.String("product_spec").
			Optional().
			MaxLen(100).
			Comment("产品规格"),

		// 计划数量
		field.Int("planned_quantity").
			Positive().
			Comment("计划生产数量（锭）"),

		field.Int("actual_quantity").
			Default(0).
			NonNegative().
			Comment("实际生产数量（锭）"),

		// 批次状态
		field.Enum("status").
			Values("in_progress", "paused", "completed", "cancelled").
			Default("in_progress").
			Comment("批次状态"),

		// 时间
		field.Time("start_time").
			Optional().
			Comment("开始时间"),

		field.Time("end_time").
			Optional().
			Comment("结束时间"),

		// 锁定状态（防止修改）
		field.Bool("is_locked").
			Default(false).
			Comment("是否锁定（锁定后不可修改）"),

		// 元数据
		// 同步元数据（Edge → Center）
		field.Enum("sync_status").
			Values("pending", "synced", "failed").
			Default("pending").
			Comment("同步状态"),

		field.Time("synced_at").
			Optional().
			Comment("同步时间"),

		field.Int("sync_retry_count").
			Default(0).
			NonNegative().
			Comment("同步重试次数"),

		field.Time("created_at").
			Default(time.Now).
			Immutable().
			Comment("创建时间"),

		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now).
			Comment("更新时间"),
	}
}

// Edges of the Lot.
func (Lot) Edges() []ent.Edge {
	return []ent.Edge{
		// 一个批次属于一个边端设备
		edge.From("edge", Edge.Type).
			Ref("lots").
			Field("edge_id").
			Unique(),

		// 一个批次有多个落纱桶
		edge.To("barrels", Barrel.Type),

		// 一个批次有多个丝锭
		edge.To("bobbins", Bobbin.Type),

		// 一个批次有多个落纱记录
		edge.To("doffings", Doffing.Type),

		// 一个批次有多个托盘
		edge.To("pallets", Pallet.Type),
	}
}

// Indexes of the Lot.
func (Lot) Indexes() []ent.Index {
	return []ent.Index{
		// 边端设备ID索引
		index.Fields("edge_id"),

		// 产品类型索引
		index.Fields("product_type"),

		// 状态索引（部分索引）
		index.Fields("status").
			Annotations(
				// 只索引非completed状态（PostgreSQL部分索引）
				// WHERE status != 'completed'
			),

		// 同步状态索引（Edge端扫描待同步记录）
		index.Fields("sync_status"),

		// 创建时间倒序索引
		index.Fields("created_at"),

		// 复合索引：边端设备+状态
		index.Fields("edge_id", "status"),
	}
}
