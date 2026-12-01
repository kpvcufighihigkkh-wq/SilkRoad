package service

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/grade"
)

// GradeDictionaryService 等级字典管理服务（Center 管理端）。
//
// 与 GradeService 的分工：GradeService 只读 bobbin_grades（质检记录，业务数据），
// 本服务管理 grades 表 —— 全厂共享的等级字典，经 base-data 下发到每台边端。
// 两者表不同、权限不同（字典仅 admin 可写），刻意不合并。
//
// 不提供删除：bobbins.grade / doffings.grade 等业务字段是字符串引用，
// 删除字典行会让历史数据指向一个不再存在的编码；停用（is_active=false）
// 即可阻止继续使用，同时保留历史语义。
type GradeDictionaryService struct {
	client *ent.Client
}

// NewGradeDictionaryService 创建等级字典管理服务
func NewGradeDictionaryService(client *ent.Client) *GradeDictionaryService {
	return &GradeDictionaryService{client: client}
}

// GradeDefinitionResponse 等级字典项响应
type GradeDefinitionResponse struct {
	ID          string    `json:"id"`
	GradeType   string    `json:"grade_type"`
	GradeCode   string    `json:"grade_code"`
	GradeName   string    `json:"grade_name"`
	Description string    `json:"description"`
	SortOrder   int       `json:"sort_order"`
	IsActive    bool      `json:"is_active"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// GradeDefinitionFilter 字典查询条件。零值表示不过滤。
type GradeDefinitionFilter struct {
	GradeType string
	// IsActive 为 nil 表示不过滤；非 nil 时按启用状态过滤。
	// 用指针而非 bool：值类型无法表达「不传」，会把 false 当成固定条件。
	IsActive *bool
}

// CreateGradeDefinitionRequest 创建等级字典请求。
//
// 不允许在这里指定 is_active：新建项默认启用。要「建完即停用」可先用
// PUT 停下，避免创建接口承担两种语义。
type CreateGradeDefinitionRequest struct {
	GradeType   string `json:"grade_type"`
	GradeCode   string `json:"grade_code"`
	GradeName   string `json:"grade_name"`
	Description string `json:"description"`
	SortOrder   int    `json:"sort_order"`
}

// UpdateGradeDefinitionRequest 更新等级字典请求。
//
// 只包含 name/description/sort_order/is_active 四个字段，刻意**不定义**
// grade_type 与 grade_code：
//   - 它们被 bobbins.grade、doffings.grade 等业务字符串引用，改动会断开历史数据；
//   - 不定义字段让整体回传实体的前端 PUT 自然忽略这两项，而不是报错或悄悄改掉。
//
// 全部字段用指针以区分「未提供」与「显式设置」：用值类型时，只改名称的请求
// 会把 sort_order 归零、把 is_active 静默停用（与 UpdateUserRequest 同一教训）。
type UpdateGradeDefinitionRequest struct {
	GradeName   *string `json:"grade_name"`
	Description *string `json:"description"`
	SortOrder   *int    `json:"sort_order"`
	IsActive    *bool   `json:"is_active"`
}

// ListGradeDefinitions 查询等级字典。
//
// 按 grade_type、sort_order 升序返回：管理界面按体系分组展示，而 provider
// 下发给边端时只按 sort_order 排序，此处再按类型分组不改变单类型内的顺序。
func (s *GradeDictionaryService) ListGradeDefinitions(ctx context.Context, f GradeDefinitionFilter) ([]*GradeDefinitionResponse, error) {
	query := s.client.Grade.Query()

	if f.GradeType != "" {
		gt, err := validateGradeType(f.GradeType)
		if err != nil {
			return nil, err
		}
		query = query.Where(grade.GradeTypeEQ(gt))
	}

	if f.IsActive != nil {
		query = query.Where(grade.IsActiveEQ(*f.IsActive))
	}

	rows, err := query.
		Order(ent.Asc(grade.FieldGradeType), ent.Asc(grade.FieldSortOrder), ent.Asc(grade.FieldGradeCode)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]*GradeDefinitionResponse, 0, len(rows))
	for _, row := range rows {
		out = append(out, toGradeDefinitionResponse(row))
	}
	return out, nil
}

// CreateGradeDefinition 创建等级字典项。
//
// 重复 (grade_type, grade_code) 由 schema 的复合唯一索引拒绝，
// 这里把约束错误映射为 ErrGradeDefinitionConflict（40003），而不是让
// ent 的原始错误冒到 500 —— 重复提交是客户端错误，不是 Center 故障。
func (s *GradeDictionaryService) CreateGradeDefinition(ctx context.Context, req *CreateGradeDefinitionRequest) (*GradeDefinitionResponse, error) {
	gt, err := validateGradeType(req.GradeType)
	if err != nil {
		return nil, err
	}

	// 编码是业务字符串的匹配键，两端的值必须逐字相等：
	// 带首尾空白的编码永远匹配不上，存进去只会是一行不可用的字典。
	// 长度按字节计（UTF-8 下一个中文字符占 3 字节），与 schema 的 MaxLen
	// 保持同一口径：ent 的 MaxLen 用 len() 校验，若这里按字符数放行，
	// 超长中文会以 ent 原始校验错误冒到 handler，变成 500 而不是 400。
	code := strings.TrimSpace(req.GradeCode)
	if n := len(code); n < 1 || n > 20 {
		return nil, &ServiceError{Code: 10001, Message: "grade_code 长度必须为 1..20 字节"}
	}

	name := strings.TrimSpace(req.GradeName)
	if n := len(name); n < 1 || n > 50 {
		return nil, &ServiceError{Code: 10001, Message: "grade_name 长度必须为 1..50 字节"}
	}

	builder := s.client.Grade.Create().
		SetGradeType(gt).
		SetGradeCode(code).
		SetGradeName(name).
		SetSortOrder(req.SortOrder).
		SetIsActive(true)
	// description 为 Optional：空描述不写，落 NULL 以保持「未填写」语义。
	if req.Description != "" {
		builder.SetDescription(req.Description)
	}

	row, err := builder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil, ErrGradeDefinitionConflict
		}
		return nil, err
	}

	return toGradeDefinitionResponse(row), nil
}

// UpdateGradeDefinition 更新等级字典项（不改 grade_type / grade_code）。
//
// 停用通过 IsActive=false 完成；Service 不做 DELETE。
func (s *GradeDictionaryService) UpdateGradeDefinition(ctx context.Context, id string, req *UpdateGradeDefinitionRequest) (*GradeDefinitionResponse, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的等级定义ID"}
	}

	builder := s.client.Grade.UpdateOneID(uid)

	if req.GradeName != nil {
		name := strings.TrimSpace(*req.GradeName)
		if n := len(name); n < 1 || n > 50 {
			return nil, &ServiceError{Code: 10001, Message: "grade_name 长度必须为 1..50 字节"}
		}
		builder.SetGradeName(name)
	}

	if req.Description != nil {
		// description 是 Optional 列：显式空串表示清空，用 Clear 写 NULL；
		// 若用 Set("") 会写入空串，报表/下发时与「未录入」不可区分。
		if *req.Description == "" {
			builder.ClearDescription()
		} else {
			builder.SetDescription(*req.Description)
		}
	}

	if req.SortOrder != nil {
		builder.SetSortOrder(*req.SortOrder)
	}

	if req.IsActive != nil {
		builder.SetIsActive(*req.IsActive)
	}

	row, err := builder.Save(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrGradeDefinitionNotFound
		}
		return nil, err
	}

	return toGradeDefinitionResponse(row), nil
}

// validateGradeType 校验 grade_type 枚举，返回给调用方的仍是 ServiceError。
//
// 复用生成代码的 GradeTypeValidator：枚举值只维护在 schema 一处，
// 避免在这里再抄一份列表而与 schema 漂移。
func validateGradeType(raw string) (grade.GradeType, error) {
	gt := grade.GradeType(raw)
	if err := grade.GradeTypeValidator(gt); err != nil {
		return "", &ServiceError{Code: 10001, Message: "grade_type 只接受 sorting / weight / final / vision / knitting"}
	}
	return gt, nil
}

func toGradeDefinitionResponse(g *ent.Grade) *GradeDefinitionResponse {
	return &GradeDefinitionResponse{
		ID:          g.ID.String(),
		GradeType:   string(g.GradeType),
		GradeCode:   g.GradeCode,
		GradeName:   g.GradeName,
		Description: g.Description,
		SortOrder:   g.SortOrder,
		IsActive:    g.IsActive,
		CreatedAt:   g.CreatedAt,
		UpdatedAt:   g.UpdatedAt,
	}
}

// 等级字典错误定义
var (
	// ErrGradeDefinitionNotFound 目标字典项不存在（404）
	ErrGradeDefinitionNotFound = &ServiceError{Code: 40001, Message: "等级定义不存在"}

	// ErrGradeDefinitionConflict (grade_type, grade_code) 已存在（409）。
	//
	// 用 40003 而非 40002：用户管理里的 40002 语义是「用户名已存在」，
	// 这里沿用 data conflict 这一更通用的码，前端按 409 状态码处理即可。
	ErrGradeDefinitionConflict = &ServiceError{Code: 40003, Message: "该等级类型下已存在相同编码"}
)
