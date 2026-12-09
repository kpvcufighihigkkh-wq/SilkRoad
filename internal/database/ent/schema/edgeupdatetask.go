package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// EdgeUpdateTask 是把某个版本包下发给某台边端的更新任务（ADR-22 / CTR-081）。
//
// 拆成「版本包」与「任务」两张表：同一个版本通常要发给多台边端，包只存
// 一份（EdgeRelease），每台边端各有一条任务记录，各自维护下载/安装状态。
//
// 状态机单向推进（CTR-084）：
//
//	pending → downloading → downloaded → installing → installed
//	                      ↘ failed
//	任意未完成状态 → cancelled
//
// 安装结果由边端上报；中心端只记录，不代替边端判定成功。
type EdgeUpdateTask struct {
	ent.Schema
}

// Fields of the EdgeUpdateTask.
func (EdgeUpdateTask) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			StorageKey("id"),

		// release_id 由边（release）维护，这里只声明字段。
		field.UUID("release_id", uuid.UUID{}).
			Comment("版本包ID"),

		// edge_id 与告警表一致：用编码定位边端，不建外键，避免边端
		// 尚未注册时下发任务直接失败。
		field.String("edge_code").
			NotEmpty().
			MaxLen(50).
			Comment("目标边端编码"),

		// target_version 冗余自版本包，边端 check 接口按它比对当前版本，
		// 不必每次连表。
		field.String("target_version").
			NotEmpty().
			MaxLen(50).
			Comment("目标版本号"),

		field.Enum("status").
			Values("pending", "downloading", "downloaded", "installing", "installed", "failed", "cancelled").
			Default("pending").
			Comment("任务状态"),

		// forced 表示不做版本比较、强制下发（CTR-083 回滚场景）。
		field.Bool("forced").
			Default(false).
			Comment("是否强制下发（允许降级）"),

		field.String("message").
			Optional().
			MaxLen(500).
			Comment("状态说明/失败原因"),

		field.String("created_by").
			Optional().
			MaxLen(50).
			Comment("发起人"),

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

// Edges of the EdgeUpdateTask.
func (EdgeUpdateTask) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("release", EdgeRelease.Type).
			Ref("tasks").
			Field("release_id").
			Required().
			Unique(),
		// 状态迁移轨迹（CTR-086）：只追加，不修改。
		edge.To("events", EdgeUpdateEvent.Type),
	}
}

// Indexes of the EdgeUpdateTask.
func (EdgeUpdateTask) Indexes() []ent.Index {
	return []ent.Index{
		// check 接口按 边端+状态 找未完成任务。
		index.Fields("edge_code", "status"),
		index.Fields("release_id"),
		index.Fields("created_at"),
	}
}
