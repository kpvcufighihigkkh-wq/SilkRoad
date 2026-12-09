package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// DefectCode 缺陷代码字典（EDGE-024）。
//
// 与 bobbingrades.defect_reason 的关系：后者是质检时写下的自由文本，
// 保留原始表述、不可改写；本表是标准代码库，用于把现场口径收敛成
// 可统计的编码。两者共存，不互相替代。
//
// 不提供删除：历史 bobbin_grades 可能引用某个编码，删除会让报告里的
// 分类失去定义。停用（is_active=false）即可阻止继续使用。
type DefectCode struct {
	ent.Schema
}

// Fields of the DefectCode.
func (DefectCode) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			StorageKey("id"),

		// 代码是现场与报表的稳定标识，必须唯一。
		field.String("code").
			Unique().
			NotEmpty().
			MaxLen(32).
			Comment("缺陷代码（唯一）"),

		field.String("name").
			NotEmpty().
			MaxLen(64).
			Comment("缺陷名称"),

		// 分类用于报表分组（如外观/物理指标/工艺）。
		field.String("category").
			MaxLen(32).
			Optional().
			Comment("缺陷分类"),

		// AutoGrade 是该缺陷建议的等级；为空表示不影响等级。
		field.String("auto_grade").
			MaxLen(8).
			Optional().
			Comment("建议等级（空=不影响等级）"),

		field.Int("sort_order").
			Default(0).
			Comment("排序值"),

		field.Bool("is_active").
			Default(true).
			Comment("是否启用"),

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

// Indexes of the DefectCode.
func (DefectCode) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("is_active"),
		index.Fields("category", "sort_order"),
	}
}
