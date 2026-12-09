package service

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/doffing"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/database/ent/spinningline"
)

// DoffingService 落纱操作服务
type DoffingService struct {
	client *ent.Client
}

// NewDoffingService 创建落纱操作服务
func NewDoffingService(client *ent.Client) *DoffingService {
	return &DoffingService{client: client}
}

// CreateDoffingRequest 创建落纱请求
type CreateDoffingRequest struct {
	SpinningLineID   string `json:"spinning_line_id" binding:"required"`
	SpinningPosition int    `json:"spinning_position" binding:"required"`
	LotID            string `json:"lot_id" binding:"required"`
	OperatorID       string `json:"operator_id"`
}

// ConfirmDoffingRequest 确认落纱请求
type ConfirmDoffingRequest struct {
	ActualWeight float64 `json:"actual_weight" binding:"required,gt=0"`
	BobbinNumber string  `json:"bobbin_number" binding:"required"`
	Grade        string  `json:"grade"`
}

// CancelDoffingRequest 取消落纱请求
type CancelDoffingRequest struct {
	Reason string `json:"reason" binding:"required"`
}

// DoffingResponse 落纱响应
type DoffingResponse struct {
	ID               string    `json:"id"`
	SpinningLineID   string    `json:"spinning_line_id"`
	SpinningPosition int       `json:"spinning_position"`
	LotID            string    `json:"lot_id"`
	OperatorID       string    `json:"operator_id,omitempty"`
	Status           string    `json:"status"`
	BobbinNumber     string    `json:"bobbin_number,omitempty"`
	ActualWeight     float64   `json:"actual_weight,omitempty"`
	Grade            string    `json:"grade,omitempty"`
	CancelReason     string    `json:"cancel_reason,omitempty"`
	DoffingTime      time.Time `json:"doffing_time"`
	ConfirmedAt      time.Time `json:"confirmed_at,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// TriggerAutomaticDoffing 按 PLC 规则动作创建一条落纱记录（EDGE-014）。
//
// 与手工 CreateDoffing 的区别只在「怎么确定线体与批次」：
// 线体按业务编码 line_number 解析（点表由现场维护，写编码比写 UUID 可靠）；
// 批次优先用配置的 lot_number，为空时取该线最新 in_progress 批次。
//
// 不传操作员：自动触发没有人在场。落纱状态一律 pending，
// 由后续确认流程补重量与锭号，和手工建单同一套状态机。
func (s *DoffingService) TriggerAutomaticDoffing(ctx context.Context, lineNumber, lotNumber string, position int) (*DoffingResponse, error) {
	lineNumber = strings.TrimSpace(lineNumber)
	if lineNumber == "" {
		return nil, &ServiceError{Code: 10001, Message: "自动落纱缺少线体编码"}
	}
	if position < 1 {
		return nil, &ServiceError{Code: 10001, Message: "自动落纱的位号必须 >= 1"}
	}

	line, err := s.client.SpinningLine.Query().
		Where(spinningline.LineNumberEQ(lineNumber)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, &ServiceError{Code: 40001, Message: "线体不存在：" + lineNumber}
		}
		return nil, err
	}

	var lotRow *ent.Lot
	if lotNumber = strings.TrimSpace(lotNumber); lotNumber != "" {
		lotRow, err = s.client.Lot.Query().Where(lot.LotNumberEQ(lotNumber)).First(ctx)
	} else {
		// 未指定批次时取最新开工的批次：现场通常一个线体同时只有一个在产批次，
		// 多批次并行时必须在规则里显式写 lot_number，不能靠猜测。
		lotRow, err = s.client.Lot.Query().
			Where(lot.StatusEQ(lot.StatusInProgress)).
			Order(ent.Desc(lot.FieldCreatedAt)).
			First(ctx)
	}
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, &ServiceError{Code: 40001, Message: "没有可落纱的批次（未指定 lot_number 且无 in_progress 批次）"}
		}
		return nil, err
	}

	// 复用 CreateDoffing：锁定校验、状态初始值、时间戳全部走同一条路径，
	// 自动与手动不会分叉出两套规则。
	return s.CreateDoffing(ctx, &CreateDoffingRequest{
		SpinningLineID:   line.ID.String(),
		SpinningPosition: position,
		LotID:            lotRow.ID.String(),
	})
}

// CreateDoffing 创建落纱操作
func (s *DoffingService) CreateDoffing(ctx context.Context, req *CreateDoffingRequest) (*DoffingResponse, error) {
	spinningLineUUID, err := uuid.Parse(req.SpinningLineID)
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的线体ID"}
	}

	lotUUID, err := uuid.Parse(req.LotID)
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的批次ID"}
	}

	// 批次锁定后不再接受新落纱（EDGE-034）。先查再建，避免锁定批次
	// 因为一次落纱悄悄多出一条记录。
	parent, err := s.client.Lot.Get(ctx, lotUUID)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, &ServiceError{Code: 40001, Message: "批次不存在"}
		}
		return nil, err
	}
	if parent.IsLocked {
		return nil, &ServiceError{Code: 30001, Message: "批次已锁定，不能新增落纱"}
	}

	var operatorUUID uuid.UUID
	if req.OperatorID != "" {
		operatorUUID, err = uuid.Parse(req.OperatorID)
		if err != nil {
			return nil, &ServiceError{Code: 10001, Message: "无效的操作员ID"}
		}
	}

	builder := s.client.Doffing.Create().
		SetSpinningLineID(spinningLineUUID).
		SetSpinningPosition(req.SpinningPosition).
		SetLotID(lotUUID).
		SetStatus(doffing.StatusPending).
		SetDoffingTime(time.Now())

	if req.OperatorID != "" {
		builder.SetOperatorID(operatorUUID)
	}

	d, err := builder.Save(ctx)
	if err != nil {
		return nil, err
	}

	return s.toDoffingResponse(d), nil
}

// GetDoffing 获取落纱详情
func (s *DoffingService) GetDoffing(ctx context.Context, id string) (*DoffingResponse, error) {
	doffingUUID, err := uuid.Parse(id)
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的落纱ID"}
	}

	d, err := s.client.Doffing.Get(ctx, doffingUUID)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, &ServiceError{Code: 40001, Message: "落纱记录不存在"}
		}
		return nil, err
	}

	return s.toDoffingResponse(d), nil
}

// ListDoffing 查询落纱记录
func (s *DoffingService) ListDoffing(ctx context.Context, page, pageSize int, spinningLineID, status string) ([]*DoffingResponse, int, error) {
	query := s.client.Doffing.Query()

	// 筛选条件
	if spinningLineID != "" {
		lineUUID, err := uuid.Parse(spinningLineID)
		if err == nil {
			query = query.Where(doffing.SpinningLineIDEQ(lineUUID))
		}
	}

	if status != "" {
		query = query.Where(doffing.StatusEQ(doffing.Status(status)))
	}

	// 总数
	total, err := query.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	// 分页查询
	doffings, err := query.
		Order(ent.Desc(doffing.FieldDoffingTime)).
		Limit(pageSize).
		Offset((page - 1) * pageSize).
		All(ctx)

	if err != nil {
		return nil, 0, err
	}

	responses := make([]*DoffingResponse, len(doffings))
	for i, d := range doffings {
		responses[i] = s.toDoffingResponse(d)
	}

	return responses, total, nil
}

// ConfirmDoffing 确认落纱
func (s *DoffingService) ConfirmDoffing(ctx context.Context, id string, req *ConfirmDoffingRequest) error {
	doffingUUID, err := uuid.Parse(id)
	if err != nil {
		return &ServiceError{Code: 10001, Message: "无效的落纱ID"}
	}

	d, err := s.client.Doffing.Get(ctx, doffingUUID)
	if err != nil {
		if ent.IsNotFound(err) {
			return &ServiceError{Code: 40001, Message: "落纱记录不存在"}
		}
		return err
	}

	if d.Status != doffing.StatusPending {
		return &ServiceError{Code: 20001, Message: "只能确认待处理状态的落纱"}
	}

	builder := d.Update().
		SetStatus(doffing.StatusConfirmed).
		SetActualWeight(req.ActualWeight).
		SetBobbinNumber(req.BobbinNumber).
		SetConfirmedAt(time.Now())

	if req.Grade != "" {
		builder.SetGrade(req.Grade)
	}

	if err := builder.Exec(ctx); err != nil {
		return err
	}

	return nil
}

// CancelDoffing 取消落纱
func (s *DoffingService) CancelDoffing(ctx context.Context, id string, req *CancelDoffingRequest) error {
	doffingUUID, err := uuid.Parse(id)
	if err != nil {
		return &ServiceError{Code: 10001, Message: "无效的落纱ID"}
	}

	d, err := s.client.Doffing.Get(ctx, doffingUUID)
	if err != nil {
		if ent.IsNotFound(err) {
			return &ServiceError{Code: 40001, Message: "落纱记录不存在"}
		}
		return err
	}

	if d.Status == doffing.StatusConfirmed {
		return &ServiceError{Code: 20001, Message: "已确认的落纱不能取消"}
	}

	if err := d.Update().
		SetStatus(doffing.StatusCancelled).
		SetCancelReason(req.Reason).
		Exec(ctx); err != nil {
		return err
	}

	return nil
}

// toDoffingResponse 转换为响应格式
func (s *DoffingService) toDoffingResponse(d *ent.Doffing) *DoffingResponse {
	resp := &DoffingResponse{
		ID:               d.ID.String(),
		SpinningLineID:   d.SpinningLineID.String(),
		SpinningPosition: d.SpinningPosition,
		LotID:            d.LotID.String(),
		Status:           string(d.Status),
		DoffingTime:      d.DoffingTime,
		CreatedAt:        d.CreatedAt,
		UpdatedAt:        d.UpdatedAt,
	}

	if d.OperatorID != uuid.Nil {
		resp.OperatorID = d.OperatorID.String()
	}

	if d.BobbinNumber != "" {
		resp.BobbinNumber = d.BobbinNumber
	}

	if d.ActualWeight > 0 {
		resp.ActualWeight = d.ActualWeight
	}

	if d.Grade != "" {
		resp.Grade = d.Grade
	}

	if d.CancelReason != "" {
		resp.CancelReason = d.CancelReason
	}

	if !d.ConfirmedAt.IsZero() {
		resp.ConfirmedAt = d.ConfirmedAt
	}

	return resp
}
