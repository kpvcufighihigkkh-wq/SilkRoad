package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// AuditLog 操作审计日志（Center 管理端写操作与登录）。
//
// 只追加、不修改：业务代码里没有任何 Update 入口，唯一的删除路径是按
// occurred_at 的保留期清理（service.AuditService.PurgeBefore）。因此这里
// 刻意不定义 updated_at —— 它会让「审计记录不可篡改」变成一句空话。
//
// 同样刻意**不建**到 users 的外键：删除用户后审计历史必须继续可读，
// 外键（无论 CASCADE 还是 SET NULL）都会让「删号」波及历史记录。
// actor_id 只是历史快照，不承担引用完整性。
type AuditLog struct {
	ent.Schema
}

// Fields of the AuditLog.
func (AuditLog) Fields() []ent.Field {
	return []ent.Field{
		// 主键
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			StorageKey("id"),

		// 事件时间固定为写入时刻：允许调用方指定会让保留期清理与时间范围
		// 过滤失去可信基准（一条「未来」的记录永远不会被清理）。
		field.Time("occurred_at").
			Default(time.Now).
			Immutable().
			Comment("事件发生时间（写入时刻）"),

		// 登录失败时没有可信身份，actor_id 留空；actor_username 记录清洗后的输入。
		// 其余场景取 JWT claims 的 user_id。
		field.UUID("actor_id", uuid.UUID{}).
			Optional().
			Comment("操作者用户ID（登录失败时为空）"),

		// 用户名只用于展示与检索，不代表当前账号状态，因此不与 users 同步。
		field.String("actor_username").
			MaxLen(50).
			Comment("操作者用户名（登录失败时为清洗后的输入）"),

		field.String("actor_role").
			MaxLen(20).
			Comment("操作者角色（登录失败时为空）"),

		// action 是稳定的业务动作名（如 user.create），不是 HTTP 方法：
		// 前端按动作检索，路由模板/方法属于实现细节，会随重构变化。
		field.String("action").
			MaxLen(64).
			Comment("业务动作（如 user.create）"),

		field.String("resource_type").
			MaxLen(50).
			Comment("资源类型（如 user）"),

		// 创建类操作无法在不读响应体的前提下拿到新资源 ID，留空是已知精度上限。
		field.String("resource_id").
			MaxLen(64).
			Comment("资源ID（路径参数或业务码；创建类操作可为空）"),

		field.String("method").
			MaxLen(10).
			Comment("HTTP 方法"),

		// 存路由模板（c.FullPath()）而非实际路径：模板不含具体 ID，
		// 便于按端点聚合，也不会把用户输入拼进检索维度。
		field.String("route").
			MaxLen(255).
			Comment("路由模板（如 /v1/users/:id）"),

		field.Int("status_code").
			Comment("HTTP 状态码"),

		field.String("result").
			MaxLen(10).
			Comment("结果：success / failed"),

		field.String("ip").
			MaxLen(64).
			Comment("来源IP"),

		// UA 来自请求头，必须截断后存储：不限制长度会让伪造的超长 UA 撑爆表。
		field.String("user_agent").
			MaxLen(255).
			Optional().
			Comment("User-Agent（截断）"),

		// detail 只存结构化补充（如登录失败原因码），**永远不含请求体**：
		// 中间件不读 Body，登录记录只写原因码，密码/令牌在物理上无法入表。
		field.JSON("detail", map[string]any{}).
			Optional().
			Comment("结构化补充信息（不含请求体）"),
	}
}

// Edges of the AuditLog.
func (AuditLog) Edges() []ent.Edge {
	// 无外键，理由见类型注释。
	return nil
}

// Indexes of the AuditLog.
//
// 四个索引分别对应四类真实查询：按动作、按操作者、按具体资源、
// 按时间区间（含保留期清理）。不为「全表按时间倒序的分页」再建索引：
// occurred_at 索引已可支撑，额外索引只增加写放大。
func (AuditLog) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("action"),
		index.Fields("actor_id"),
		index.Fields("resource_type", "resource_id"),
		index.Fields("occurred_at"),
	}
}
