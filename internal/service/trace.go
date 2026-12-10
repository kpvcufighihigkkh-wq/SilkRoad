package service

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbin"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbingrade"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
)

// traceBatchSize 限制 IN 查询的 ID 数量。
//
// PostgreSQL 单条语句最多 65535 个参数、SQLite 更少；一个大批次可能有
// 上千个丝锭。按批查询再合并，既不触碰参数上限，也能在两端行为一致。
const traceBatchSize = 1000

// LotTraceSummary 是追溯链上一个批次的摘要。
type LotTraceSummary struct {
	LotNumber       string       `json:"lot_number"`
	ProductType     string       `json:"product_type"`
	Status          string       `json:"status"`
	PlannedQuantity int          `json:"planned_quantity"`
	ActualQuantity  int          `json:"actual_quantity"`
	BobbinCount     int          `json:"bobbin_count"`
	GradeCounts     []GradeCount `json:"grade_counts"`
	StartTime       string       `json:"start_time,omitempty"`
	EndTime         string       `json:"end_time,omitempty"`
}

// POYToDTYResponse 是「POY → DTY」追溯结果（CTR-015）。
//
// POY 为空表示没有找到该编号的 POY 批次（服务层会先报错，不会返回空对象）。
type POYToDTYResponse struct {
	POY             *LotTraceSummary  `json:"poy"`
	DTY             []LotTraceSummary `json:"dty"`
	TotalDTYLots    int               `json:"total_dty_lots"`
	TotalDTYBobbins int               `json:"total_dty_bobbins"`
}

// POYToDTY 按 POY 批次编号查出所有引用它的 DTY 批次，并附质量摘要。
//
// 关联依据是 DTY 批次的 source_lot_number（投产时录入），不是批次号推断：
// 命名规则随客户变化，凭字符串猜上下游会在换产品或人工补录时给出错误链路。
func (s *ReportService) POYToDTY(ctx context.Context, poyLotNumber string) (*POYToDTYResponse, error) {
	number := strings.TrimSpace(poyLotNumber)
	if number == "" {
		return nil, &ServiceError{Code: 10001, Message: "poy_lot_number 不能为空"}
	}

	poy, err := s.client.Lot.Query().Where(lot.LotNumberEQ(number)).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, &ServiceError{Code: 40001, Message: "批次不存在：" + number}
		}
		return nil, err
	}
	if poy.ProductType != lot.ProductTypePOY {
		return nil, &ServiceError{Code: 10001, Message: "该批次不是 POY：" + number}
	}

	poySummary, err := s.lotTraceSummary(ctx, poy)
	if err != nil {
		return nil, err
	}

	dtyLots, err := s.client.Lot.Query().
		Where(
			lot.SourceLotNumberEQ(number),
			lot.ProductTypeEQ(lot.ProductTypeDTY),
		).
		Order(ent.Asc(lot.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	resp := &POYToDTYResponse{
		POY:          poySummary,
		DTY:          make([]LotTraceSummary, 0, len(dtyLots)),
		TotalDTYLots: len(dtyLots),
	}
	for _, dty := range dtyLots {
		summary, err := s.lotTraceSummary(ctx, dty)
		if err != nil {
			return nil, err
		}
		resp.TotalDTYBobbins += summary.BobbinCount
		resp.DTY = append(resp.DTY, *summary)
	}
	return resp, nil
}

// lotTraceSummary 汇总一个批次的产量与等级分布。
func (s *ReportService) lotTraceSummary(ctx context.Context, l *ent.Lot) (*LotTraceSummary, error) {
	ids, err := s.client.Bobbin.Query().Where(bobbin.LotIDEQ(l.ID)).IDs(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := s.gradeCountsForBobbins(ctx, ids)
	if err != nil {
		return nil, err
	}

	summary := &LotTraceSummary{
		LotNumber:       l.LotNumber,
		ProductType:     string(l.ProductType),
		Status:          string(l.Status),
		PlannedQuantity: l.PlannedQuantity,
		ActualQuantity:  l.ActualQuantity,
		BobbinCount:     len(ids),
		GradeCounts:     counts,
	}
	if !l.StartTime.IsZero() {
		summary.StartTime = l.StartTime.Format(time.RFC3339)
	}
	if !l.EndTime.IsZero() {
		summary.EndTime = l.EndTime.Format(time.RFC3339)
	}
	return summary, nil
}

// gradeCountsForBobbins 按等级聚合丝锭质检记录；分批查询并合并计数。
func (s *ReportService) gradeCountsForBobbins(ctx context.Context, ids []uuid.UUID) ([]GradeCount, error) {
	merged := make(map[string]int)
	for start := 0; start < len(ids); start += traceBatchSize {
		end := start + traceBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		var rows []gradeGroupRow
		if err := s.client.BobbinGrade.Query().
			Where(bobbingrade.BobbinIDIn(ids[start:end]...)).
			GroupBy(bobbingrade.FieldGrade).
			Aggregate(ent.Count()).
			Scan(ctx, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			merged[row.Grade] += row.Count
		}
	}

	counts := make([]GradeCount, 0, len(merged))
	for grade, count := range merged {
		counts = append(counts, GradeCount{Grade: grade, Count: count})
	}
	// 固定按等级名排序，前端渲染稳定；无记录时返回空切片而不是 null。
	sort.Slice(counts, func(i, j int) bool { return counts[i].Grade < counts[j].Grade })
	return counts, nil
}
