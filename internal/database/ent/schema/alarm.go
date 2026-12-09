package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// Alarm 是一条阈值告警实例（ADR-16 / CTR-060）。
//
// 规则命中时生成 active 记录，条件解除时置为 resolved；同一条规则
// 重复命中复用同一条 active 记录（按 rule_code + device + point 定位），
// 不会刷出一堆重复告警。
//
// 与 PLC 规则的分工：规则描述「什么条件下算异常」（配置），
// 本表记录「异常何时发生、何时解除」（事实）。规则删改不影响历史告警。
type Alarm struct {
	ent.Schema
}

// Fields of the Alarm.
func (Alarm) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			StorageKey("id"),

		// edge_id 是告警来源边端；Center 侧由鉴权结果写入，边端载荷不采信。
		field.UUID("edge_id", uuid.UUID{}).
			Optional().
			Comment("来源边端ID"),

		// rule_code 是产生告警的 PLC 规则编码，用于定位与去重。
		field.String("rule_code").
			NotEmpty().
			MaxLen(64).
			Comment("规则编码"),

		field.String("device").
			NotEmpty().
			MaxLen(64).
			Comment("设备编码"),

		field.String("point").
			NotEmpty().
			MaxLen(128).
			Comment("触发点位"),

		// level 只取 info / warning / critical，排序与通知策略由此决定。
		field.Enum("level").
			Values("info", "warning", "critical").
			Default("warning").
			Comment("告警级别"),

		field.String("message").
			Optional().
			MaxLen(255).
			Comment("告警内容"),

		// value 是触发时的点位值（字符串化），便于事后核对。
		field.String("value").
			Optional().
			MaxLen(64).
			Comment("触发值"),

		field.Enum("status").
			Values("active", "resolved").
			Default("active").
			Comment("告警状态"),

		field.Time("fired_at").
			Default(time.Now).
			Comment("首次触发时间"),

		field.Time("resolved_at").
			Optional().
			Comment("解除时间"),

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

// Edges of the Alarm.
func (Alarm) Edges() []ent.Edge {
	return nil
}

// Indexes of the Alarm.
func (Alarm) Indexes() []ent.Index {
	return []ent.Index{
		// 活跃告警按 规则+设备+点位 定位：同一异常不重复成行。
		index.Fields("rule_code", "device", "point"),
		index.Fields("status"),
		index.Fields("fired_at"),
		index.Fields("sync_status"),
	}
}
