package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// EdgeUpdateEvent 记录一次更新任务状态迁移（CTR-086）。
//
// 任务表只保留当前状态（便于按状态过滤），本表保留完整轨迹：
// 谁在什么时候把任务从哪个状态推进到哪个状态、失败原因是什么。
// 只追加、不修改：历史被改写就失去「什么时候出的问题」这一价值。
type EdgeUpdateEvent struct {
	ent.Schema
}

// Fields of the EdgeUpdateEvent.
func (EdgeUpdateEvent) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			StorageKey("id"),

		// task_id 由边（task）维护，这里只声明字段。
		field.UUID("task_id", uuid.UUID{}).
			Comment("更新任务ID"),

		field.String("edge_code").
			NotEmpty().
			MaxLen(50).
			Comment("目标边端编码"),

		// from_status 为空表示任务创建（首次进入 pending）。
		field.String("from_status").
			Optional().
			MaxLen(20).
			Comment("迁移前状态"),

		field.String("to_status").
			NotEmpty().
			MaxLen(20).
			Comment("迁移后状态"),

		field.String("message").
			Optional().
			MaxLen(500).
			Comment("状态说明/失败原因"),

		field.Time("created_at").
			Default(time.Now).
			Immutable().
			Comment("发生时间"),
	}
}

// Edges of the EdgeUpdateEvent.
func (EdgeUpdateEvent) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("task", EdgeUpdateTask.Type).
			Ref("events").
			Field("task_id").
			Required().
			Unique(),
	}
}

// Indexes of the EdgeUpdateEvent.
func (EdgeUpdateEvent) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("task_id", "created_at"),
		index.Fields("edge_code"),
	}
}
