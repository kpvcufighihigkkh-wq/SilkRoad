package service

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/auditlog"
)

// AuditPurgeBatchSize 单轮删除的行数上限。
//
// 保留期清理可能一次命中几十万行历史；单条 DELETE 全量删除会长时间占住
// 表锁并撑爆 WAL。分批删除让每轮的锁持有时间可控，也便于在日志里看到进度。
const AuditPurgeBatchSize = 500

// AuditService 操作审计服务（Center 管理端）。
//
// 只暴露写入、查询与按时间清理三个入口，刻意**不提供** Update/DeleteOne：
// 审计只追加，任何修改接口都会让「日志可信」这一前提失效。
type AuditService struct {
	client *ent.Client
}

// NewAuditService 创建审计服务。
//
// client 允许为 nil：测试会以 nil 装配路由（见 real_router_test.go），
// 此时 Record 返回错误、由调用方 fail-open 记日志，而不是 panic。
func NewAuditService(client *ent.Client) *AuditService {
	return &AuditService{client: client}
}

// AuditEntry 一条待写入的审计记录。
//
// 不含 OccurredAt：事件时间由 schema 默认值取写入时刻，调用方无权指定。
// 也不含任何请求体字段 —— 这是「密码/令牌物理上无法入表」的结构性保证，
// 而不是依赖调用方自觉脱敏。
type AuditEntry struct {
	// ActorID 为 nil 表示没有可信身份（登录失败、设备凭证）。
	ActorID       *uuid.UUID
	ActorUsername string
	ActorRole     string
	Action        string
	ResourceType  string
	ResourceID    string
	Method        string
	Route         string
	StatusCode    int
	// Result 只接受 success / failed。
	Result    string
	IP        string
	UserAgent string
	// Detail 是结构化补充（如登录失败原因码），不得包含请求体。
	Detail map[string]any
}

// AuditFilter 审计列表过滤条件。零值表示不过滤。
type AuditFilter struct {
	From         *time.Time
	To           *time.Time
	ActorID      string
	Action       string
	ResourceType string
	Result       string
}

// AuditLogResponse 审计记录响应。
type AuditLogResponse struct {
	ID            string         `json:"id"`
	OccurredAt    time.Time      `json:"occurred_at"`
	ActorID       *string        `json:"actor_id,omitempty"`
	ActorUsername string         `json:"actor_username"`
	ActorRole     string         `json:"actor_role"`
	Action        string         `json:"action"`
	ResourceType  string         `json:"resource_type"`
	ResourceID    string         `json:"resource_id"`
	Method        string         `json:"method"`
	Route         string         `json:"route"`
	StatusCode    int            `json:"status_code"`
	Result        string         `json:"result"`
	IP            string         `json:"ip"`
	UserAgent     string         `json:"user_agent,omitempty"`
	Detail        map[string]any `json:"detail,omitempty"`
}

// Record 写入一条审计记录。
//
// 调用方必须使用带短超时的 context（中间件用 Background + 2s）：
// 审计失败只应记日志、不阻断业务，因此这里只返回错误、不做任何重试 ——
// 重试会把「库抖动」放大成「每次请求多等一个超时」。
func (s *AuditService) Record(ctx context.Context, e *AuditEntry) (*AuditLogResponse, error) {
	if s == nil || s.client == nil {
		return nil, errors.New("audit: 数据库客户端未初始化")
	}
	if e == nil {
		return nil, &ServiceError{Code: 10001, Message: "审计条目不能为空"}
	}
	if e.Action == "" {
		return nil, &ServiceError{Code: 10001, Message: "审计条目缺少 action"}
	}
	if err := validateAuditResult(e.Result); err != nil {
		return nil, err
	}

	builder := s.client.AuditLog.Create().
		SetActorUsername(e.ActorUsername).
		SetActorRole(e.ActorRole).
		SetAction(e.Action).
		SetResourceType(e.ResourceType).
		SetResourceID(e.ResourceID).
		SetMethod(e.Method).
		SetRoute(e.Route).
		SetStatusCode(e.StatusCode).
		SetResult(e.Result).
		SetIP(e.IP)

	if e.ActorID != nil {
		builder.SetActorID(*e.ActorID)
	}
	// 空 UA 不写，落 NULL 以保持「未提供」语义（Optional 列）。
	if e.UserAgent != "" {
		builder.SetUserAgent(e.UserAgent)
	}
	if e.Detail != nil {
		builder.SetDetail(e.Detail)
	}

	row, err := builder.Save(ctx)
	if err != nil {
		return nil, err
	}
	return toAuditLogResponse(row), nil
}

// List 查询审计记录（按 occurred_at 倒序，最新在前）。
//
// 总数在分页前用 Clone 统计：先 count 再 offset/limit 是 ent 的正确用法，
// 直接对已加 Limit 的查询 Count 会得到「当前页行数」而不是总数。
func (s *AuditService) List(ctx context.Context, f AuditFilter, page, pageSize int) ([]*AuditLogResponse, int, error) {
	if s == nil || s.client == nil {
		return nil, 0, errors.New("audit: 数据库客户端未初始化")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}

	query := s.client.AuditLog.Query()
	if f.From != nil {
		query = query.Where(auditlog.OccurredAtGTE(*f.From))
	}
	if f.To != nil {
		query = query.Where(auditlog.OccurredAtLTE(*f.To))
	}
	if f.ActorID != "" {
		id, err := uuid.Parse(f.ActorID)
		if err != nil {
			return nil, 0, &ServiceError{Code: 10001, Message: "actor_id 不是合法的 UUID"}
		}
		query = query.Where(auditlog.ActorIDEQ(id))
	}
	if f.Action != "" {
		query = query.Where(auditlog.ActionEQ(f.Action))
	}
	if f.ResourceType != "" {
		query = query.Where(auditlog.ResourceTypeEQ(f.ResourceType))
	}
	if f.Result != "" {
		if err := validateAuditResult(f.Result); err != nil {
			return nil, 0, err
		}
		query = query.Where(auditlog.ResultEQ(f.Result))
	}

	total, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	rows, err := query.
		Order(ent.Desc(auditlog.FieldOccurredAt), ent.Desc(auditlog.FieldID)).
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		All(ctx)
	if err != nil {
		return nil, 0, err
	}

	out := make([]*AuditLogResponse, 0, len(rows))
	for _, row := range rows {
		out = append(out, toAuditLogResponse(row))
	}
	return out, total, nil
}

// PurgeBefore 删除 occurred_at 严格早于 cutoff 的记录，返回删除行数。
//
// 边界必须用严格小于：保留期语义是「保留最近 N 天」，cutoff 当刻的记录
// 仍在窗口内。若用 LTE，连续调用时同一条边界记录会被反复纳入删除集合。
func (s *AuditService) PurgeBefore(ctx context.Context, cutoff time.Time) (int, error) {
	if s == nil || s.client == nil {
		return 0, errors.New("audit: 数据库客户端未初始化")
	}

	total := 0
	for {
		ids, err := s.client.AuditLog.Query().
			Where(auditlog.OccurredAtLT(cutoff)).
			Limit(AuditPurgeBatchSize).
			IDs(ctx)
		if err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}

		n, err := s.client.AuditLog.Delete().
			Where(auditlog.IDIn(ids...)).
			Exec(ctx)
		total += n
		if err != nil {
			return total, err
		}
		// 查到却删不动（例如并发写入把行改走）时主动退出，避免死循环。
		if n == 0 {
			return total, errors.New("audit: 保留期清理未能删除已查到的记录")
		}
	}
}

func validateAuditResult(result string) error {
	if result != "success" && result != "failed" {
		return &ServiceError{Code: 10001, Message: "result 只接受 success / failed"}
	}
	return nil
}

func toAuditLogResponse(row *ent.AuditLog) *AuditLogResponse {
	resp := &AuditLogResponse{
		ID:            row.ID.String(),
		OccurredAt:    row.OccurredAt,
		ActorUsername: row.ActorUsername,
		ActorRole:     row.ActorRole,
		Action:        row.Action,
		ResourceType:  row.ResourceType,
		ResourceID:    row.ResourceID,
		Method:        row.Method,
		Route:         row.Route,
		StatusCode:    row.StatusCode,
		Result:        row.Result,
		IP:            row.IP,
		UserAgent:     row.UserAgent,
		Detail:        row.Detail,
	}
	if row.ActorID != uuid.Nil {
		id := row.ActorID.String()
		resp.ActorID = &id
	}
	return resp
}
