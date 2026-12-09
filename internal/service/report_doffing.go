package service

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent/doffing"
)

// DoffingStatsGroupBy 允许的分组维度。
const (
	DoffingGroupByDay      = "day"
	DoffingGroupByLine     = "line"
	DoffingGroupByOperator = "operator"
)

// DoffingStatRow 是落纱统计的一行。
//
// Key 的含义随 GroupBy 变化：day 是 YYYY-MM-DD，line 是线体 UUID，
// operator 是操作员 UUID（未记录操作员的落纱 key 为空串，而不是丢失）。
type DoffingStatRow struct {
	Key          string  `json:"key"`
	DoffingCount int     `json:"doffing_count"`
	ActualWeight float64 `json:"actual_weight"`
}

// DoffingStatsResponse 是边端落纱计数统计的响应体（EDGE-015）。
type DoffingStatsResponse struct {
	Range   ReportRange      `json:"range"`
	GroupBy string           `json:"group_by"`
	Rows    []DoffingStatRow `json:"rows"`
}

// DoffingStats 按日/产线/操作员汇总区间内的落纱数量与重量。
//
// 统计口径与 MachineOperator 一致：排除 cancelled（作废的落纱不是产量），
// pending 与 confirmed 都计入 —— 落纱动作已经发生。
//
// 为什么在 Go 里聚合而不是 SQL GROUP BY：day 维度需要按本地时区取日期，
// 而本服务同时服务 SQLite（Edge）与 PostgreSQL（Center），两边的日期函数
// 写法不同。区间由调用方限制跨度，内存聚合的量级可控。
func (s *ReportService) DoffingStats(ctx context.Context, start, end time.Time, groupBy string) (*DoffingStatsResponse, error) {
	switch groupBy {
	case DoffingGroupByDay, DoffingGroupByLine, DoffingGroupByOperator:
	default:
		return nil, &ServiceError{Code: 10001,
			Message: fmt.Sprintf("无效的分组维度 %q（支持 day/line/operator）", groupBy)}
	}

	rows, err := s.client.Doffing.Query().
		Where(
			doffing.DoffingTimeGTE(start),
			doffing.DoffingTimeLT(end),
			doffing.StatusNEQ(doffing.StatusCancelled),
		).
		All(ctx)
	if err != nil {
		return nil, err
	}

	agg := make(map[string]*DoffingStatRow)
	for _, d := range rows {
		var key string
		switch groupBy {
		case DoffingGroupByDay:
			// 现场按本地时区交接班，日期必须与操作员看到的一致。
			key = d.DoffingTime.Local().Format("2006-01-02")
		case DoffingGroupByLine:
			key = d.SpinningLineID.String()
		case DoffingGroupByOperator:
			// Optional 的 UUID 字段生成非指针类型，未记录时是 uuid.Nil；
			// 不能判断 nil，否则编译不过。
			if d.OperatorID != uuid.Nil {
				key = d.OperatorID.String()
			}
		}
		row, ok := agg[key]
		if !ok {
			row = &DoffingStatRow{Key: key}
			agg[key] = row
		}
		row.DoffingCount++
		row.ActualWeight += d.ActualWeight
	}

	out := make([]DoffingStatRow, 0, len(agg))
	for _, r := range agg {
		out = append(out, *r)
	}
	sortDoffingStats(out, groupBy)

	return &DoffingStatsResponse{
		Range: ReportRange{
			Start: start.UTC().Format(time.RFC3339),
			End:   end.UTC().Format(time.RFC3339),
		},
		GroupBy: groupBy,
		Rows:    out,
	}, nil
}

// sortDoffingStats 给输出一个稳定顺序：day 按日期升序，
// 其余按数量降序、同数量按 key 升序。
func sortDoffingStats(rows []DoffingStatRow, groupBy string) {
	if groupBy == DoffingGroupByDay {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
		return
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].DoffingCount != rows[j].DoffingCount {
			return rows[i].DoffingCount > rows[j].DoffingCount
		}
		return rows[i].Key < rows[j].Key
	})
}
