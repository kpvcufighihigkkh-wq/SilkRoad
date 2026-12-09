package service

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/defectcode"
)

// DefectCodeService 缺陷代码字典管理服务。
//
// 字典由 Center 维护，经 base-data 下发到每台边端；Edge 只读。
// 不提供删除：历史 bobbin_grades 可能引用某个编码，删除会让报告分类
// 失去定义；停用（is_active=false）即可阻止继续使用。
type DefectCodeService struct {
	client *ent.Client
}

// NewDefectCodeService 创建缺陷代码服务。
func NewDefectCodeService(client *ent.Client) *DefectCodeService {
	return &DefectCodeService{client: client}
}

// DefectCodeResponse 是缺陷代码的响应体。
type DefectCodeResponse struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Category  string    `json:"category,omitempty"`
	AutoGrade string    `json:"auto_grade,omitempty"`
	SortOrder int       `json:"sort_order"`
	IsActive  bool      `json:"is_active"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DefectCodeFilter 查询条件。零值表示不过滤。
type DefectCodeFilter struct {
	Category string
	// IsActive 为 nil 表示不过滤；用指针区分「不传」与「显式 false」。
	IsActive *bool
}

// CreateDefectCodeRequest 创建缺陷代码请求。
//
// 不允许指定 is_active：新建即启用；要建完即停用可先建再 PUT。
type CreateDefectCodeRequest struct {
	Code      string `json:"code"`
	Name      string `json:"name"`
	Category  string `json:"category"`
	AutoGrade string `json:"auto_grade"`
	SortOrder int    `json:"sort_order"`
}

// UpdateDefectCodeRequest 更新缺陷代码请求。
//
// code 不可改：它是历史质检记录与报表的匹配键。其余字段用指针区分
// 「未提供」与「显式设置」。
type UpdateDefectCodeRequest struct {
	Name      *string `json:"name"`
	Category  *string `json:"category"`
	AutoGrade *string `json:"auto_grade"`
	SortOrder *int    `json:"sort_order"`
	IsActive  *bool   `json:"is_active"`
}

// ListDefectCodes 查询缺陷代码。
func (s *DefectCodeService) ListDefectCodes(ctx context.Context, f DefectCodeFilter) ([]*DefectCodeResponse, error) {
	query := s.client.DefectCode.Query()
	if f.Category != "" {
		query = query.Where(defectcode.CategoryEQ(f.Category))
	}
	if f.IsActive != nil {
		query = query.Where(defectcode.IsActiveEQ(*f.IsActive))
	}

	rows, err := query.
		Order(ent.Asc(defectcode.FieldSortOrder), ent.Asc(defectcode.FieldCode)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]*DefectCodeResponse, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDefectCodeResponse(row))
	}
	return out, nil
}

// CreateDefectCode 创建缺陷代码。
func (s *DefectCodeService) CreateDefectCode(ctx context.Context, req *CreateDefectCodeRequest) (*DefectCodeResponse, error) {
	code := strings.TrimSpace(req.Code)
	if n := len(code); n < 1 || n > 32 {
		return nil, &ServiceError{Code: 10001, Message: "code 长度必须为 1..32 字节"}
	}
	name := strings.TrimSpace(req.Name)
	if n := len(name); n < 1 || n > 64 {
		return nil, &ServiceError{Code: 10001, Message: "name 长度必须为 1..64 字节"}
	}

	builder := s.client.DefectCode.Create().
		SetCode(code).
		SetName(name).
		SetSortOrder(req.SortOrder).
		SetIsActive(true)
	// Optional 列空值不写，保持「未填写」语义。
	if v := strings.TrimSpace(req.Category); v != "" {
		builder.SetCategory(v)
	}
	if v := strings.TrimSpace(req.AutoGrade); v != "" {
		builder.SetAutoGrade(v)
	}

	row, err := builder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil, ErrDefectCodeConflict
		}
		return nil, err
	}
	return toDefectCodeResponse(row), nil
}

// UpdateDefectCode 更新缺陷代码（不改 code）。
func (s *DefectCodeService) UpdateDefectCode(ctx context.Context, id string, req *UpdateDefectCodeRequest) (*DefectCodeResponse, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的缺陷代码ID"}
	}

	builder := s.client.DefectCode.UpdateOneID(uid)

	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if n := len(name); n < 1 || n > 64 {
			return nil, &ServiceError{Code: 10001, Message: "name 长度必须为 1..64 字节"}
		}
		builder.SetName(name)
	}
	if req.Category != nil {
		// Optional 列：显式空串表示清空，写 NULL 而不是空串。
		if v := strings.TrimSpace(*req.Category); v == "" {
			builder.ClearCategory()
		} else {
			builder.SetCategory(v)
		}
	}
	if req.AutoGrade != nil {
		if v := strings.TrimSpace(*req.AutoGrade); v == "" {
			builder.ClearAutoGrade()
		} else {
			builder.SetAutoGrade(v)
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
			return nil, ErrDefectCodeNotFound
		}
		return nil, err
	}
	return toDefectCodeResponse(row), nil
}

func toDefectCodeResponse(d *ent.DefectCode) *DefectCodeResponse {
	return &DefectCodeResponse{
		ID:        d.ID.String(),
		Code:      d.Code,
		Name:      d.Name,
		Category:  d.Category,
		AutoGrade: d.AutoGrade,
		SortOrder: d.SortOrder,
		IsActive:  d.IsActive,
		CreatedAt: d.CreatedAt,
		UpdatedAt: d.UpdatedAt,
	}
}

// 缺陷代码错误定义
var (
	ErrDefectCodeNotFound = &ServiceError{Code: 40001, Message: "缺陷代码不存在"}
	ErrDefectCodeConflict = &ServiceError{Code: 40003, Message: "缺陷代码已存在"}
)
