package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// EdgeRelease 是一个边端更新包（ADR-22 / CTR-080）。
//
// 只存元数据；文件本体放在 OTA_DIR/<version>/ 下，按版本隔离（CTR-090）。
// 版本号不可修改：它是任务与文件目录的定位键。
type EdgeRelease struct {
	ent.Schema
}

// Fields of the EdgeRelease.
func (EdgeRelease) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			StorageKey("id"),

		// version 必须全局唯一且单调递增（CTR-088），由服务层校验。
		field.String("version").
			Unique().
			NotEmpty().
			MaxLen(50).
			Comment("版本号（语义化版本，如 1.2.3）"),

		field.String("file_name").
			NotEmpty().
			MaxLen(255).
			Comment("原始文件名"),

		field.Int64("size").
			Positive().
			Comment("包大小（字节）"),

		// sha256 由服务端对收到的字节计算，不采信客户端声明（CTR-087）。
		field.String("sha256").
			NotEmpty().
			MaxLen(64).
			Comment("SHA256 校验和"),

		// signature 是发布方用 Ed25519 私钥对包体签名后的 base64 值（CTR-089）。
		// 中心只存储与下发，不持有私钥；边端配置公钥后才强制校验。
		field.String("signature").
			Optional().
			MaxLen(128).
			Comment("Ed25519 签名（base64）"),

		field.String("notes").
			Optional().
			MaxLen(500).
			Comment("发布说明"),

		field.String("created_by").
			Optional().
			MaxLen(50).
			Comment("上传人"),

		field.Time("created_at").
			Default(time.Now).
			Immutable().
			Comment("创建时间"),
	}
}

// Edges of the EdgeRelease.
func (EdgeRelease) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("tasks", EdgeUpdateTask.Type),
	}
}

// Indexes of the EdgeRelease.
func (EdgeRelease) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("created_at"),
	}
}
