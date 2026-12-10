package service

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbin"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbingrade"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
)

// SPC 的样本上限与图表点数上限（CTR-012）。
//
// 统计量需要对全部样本计算，图表只需要最近的若干个点。两个上限分开：
// 样本上限防止一个 366 天区间把内存打满；点数上限保证响应体可传输。
const (
	SPCMaxSamples = 10000
	SPCMaxPoints  = 500
)

// SPCPoint 是控制图上的一个样本点。
type SPCPoint struct {
	InspectedAt      string  `json:"inspected_at"`
	Value            float64 `json:"value"`
	Grade            string  `json:"grade"`
	LotNumber        string  `json:"lot_number"`
	ProductType      string  `json:"product_type"`
	BobbinNumber     string  `json:"bobbin_number"`
	SpinningPosition int     `json:"spinning_position"`
	// Violation 取值：above_ucl / below_lcl / 空串（受控）。
	Violation string `json:"violation"`
}

// SPCResponse 是质量趋势（SPC）响应体。
type SPCResponse struct {
	Range        ReportRange `json:"range"`
	Metric       string      `json:"metric"`
	SampleSize   int         `json:"sample_size"`
	Mean         float64     `json:"mean"`
	StdDev       float64     `json:"stddev"`
	UCL          float64     `json:"ucl"`
	LCL          float64     `json:"lcl"`
	OutOfControl int         `json:"out_of_control"`
	Truncated    bool        `json:"truncated"`
	Points       []SPCPoint  `json:"points"`
}

// SPC 生成 final_score 的 X-bar 控制图数据（CTR-012）。
//
// 口径说明：
//   - 只统计已录入综合得分（final_score 非 NULL）的质检记录；「没评分」
//     不等于 0 分，混入会把均值和标准差一起拉偏。
//   - 标准差用样本标准差（n-1）；n < 2 时 σ 无意义，UCL/LCL 收敛到均值，
//     且不判越限 —— 一个点自己和自己比较永远「受控」。
//   - 控制限取 mean ± 3σ（经典 Shewhart 控制图）。
//   - lot_id 过滤按丝锭归属批次；统计与图表使用同一批样本，避免两套口径。
func (s *ReportService) SPC(ctx context.Context, start, end time.Time, lotID *uuid.UUID) (*SPCResponse, error) {
	rows, err := s.client.BobbinGrade.Query().
		Where(
			bobbingrade.InspectedAtGTE(start),
			bobbingrade.InspectedAtLT(end),
			bobbingrade.FinalScoreNotNil(),
		).
		Order(ent.Asc(bobbingrade.FieldInspectedAt)).
		Limit(SPCMaxSamples + 1).
		All(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) > SPCMaxSamples {
		return nil, &ServiceError{
			Code:    10001,
			Message: fmt.Sprintf("区间内样本超过 %d 条，请缩小时间范围或按批次过滤", SPCMaxSamples),
		}
	}

	// 批次过滤：先取该批次的丝锭 ID 集合，再在内存里筛选。比在 SQL 里
	// 拼 IN 子查询简单，且不依赖方言；批次内的丝锭数天然有界。
	if lotID != nil {
		ids, err := s.client.Bobbin.Query().
			Where(bobbin.LotIDEQ(*lotID)).
			IDs(ctx)
		if err != nil {
			return nil, err
		}
		inLot := make(map[uuid.UUID]struct{}, len(ids))
		for _, id := range ids {
			inLot[id] = struct{}{}
		}
		filtered := rows[:0]
		for _, row := range rows {
			if _, ok := inLot[row.BobbinID]; ok {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}

	resp := &SPCResponse{
		Range:  ReportRange{Start: start.Format(time.RFC3339), End: end.Format(time.RFC3339)},
		Metric: "final_score",
		Points: make([]SPCPoint, 0, len(rows)),
	}
	if len(rows) == 0 {
		return resp, nil
	}

	values := make([]float64, 0, len(rows))
	for _, row := range rows {
		values = append(values, row.FinalScore)
	}
	mean, stddev := meanStdDev(values)
	resp.SampleSize = len(values)
	resp.Mean = round3(mean)
	resp.StdDev = round3(stddev)
	if len(values) >= 2 {
		resp.UCL = round3(mean + 3*stddev)
		resp.LCL = round3(mean - 3*stddev)
	} else {
		resp.UCL, resp.LCL = resp.Mean, resp.Mean
	}

	// 元数据：一次批量取丝锭与批次，避免逐点查询（N+1）。
	bobbinIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		bobbinIDs = append(bobbinIDs, row.BobbinID)
	}
	bobbins, err := s.client.Bobbin.Query().Where(bobbin.IDIn(bobbinIDs...)).All(ctx)
	if err != nil {
		return nil, err
	}
	bobbinByID := make(map[uuid.UUID]*ent.Bobbin, len(bobbins))
	lotIDs := make([]uuid.UUID, 0, len(bobbins))
	seenLot := make(map[uuid.UUID]struct{}, len(bobbins))
	for _, b := range bobbins {
		bobbinByID[b.ID] = b
		if _, ok := seenLot[b.LotID]; !ok {
			seenLot[b.LotID] = struct{}{}
			lotIDs = append(lotIDs, b.LotID)
		}
	}
	lots, err := s.client.Lot.Query().Where(lot.IDIn(lotIDs...)).All(ctx)
	if err != nil {
		return nil, err
	}
	lotByID := make(map[uuid.UUID]*ent.Lot, len(lots))
	for _, l := range lots {
		lotByID[l.ID] = l
	}

	for _, row := range rows {
		point := SPCPoint{
			InspectedAt: row.InspectedAt.UTC().Format(time.RFC3339),
			Value:       round3(row.FinalScore),
			Grade:       row.Grade,
		}
		if b := bobbinByID[row.BobbinID]; b != nil {
			point.BobbinNumber = b.BobbinNumber
			point.SpinningPosition = b.SpinningPosition
			if l := lotByID[b.LotID]; l != nil {
				point.LotNumber = l.LotNumber
				point.ProductType = string(l.ProductType)
			}
		}
		if len(values) >= 2 {
			switch {
			case row.FinalScore > mean+3*stddev:
				point.Violation = "above_ucl"
			case row.FinalScore < mean-3*stddev:
				point.Violation = "below_lcl"
			}
		}
		if point.Violation != "" {
			resp.OutOfControl++
		}
		resp.Points = append(resp.Points, point)
	}

	// 图表只保留最近的点；统计量仍基于全部样本。
	if len(resp.Points) > SPCMaxPoints {
		resp.Points = resp.Points[len(resp.Points)-SPCMaxPoints:]
		resp.Truncated = true
	}
	return resp, nil
}

func meanStdDev(values []float64) (float64, float64) {
	if len(values) == 0 {
		return 0, 0
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	mean := sum / float64(len(values))
	if len(values) < 2 {
		return mean, 0
	}
	var squares float64
	for _, v := range values {
		squares += (v - mean) * (v - mean)
	}
	return mean, math.Sqrt(squares / float64(len(values)-1))
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}
