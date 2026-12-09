package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/alarm"
)

// AlarmService 阈值告警服务（ADR-16 / CTR-060）。
//
// 告警由 PLC 规则动作产生：条件成立生成 active 记录，解除时置 resolved。
// 同一条规则（规则编码 + 设备 + 点位）在解除前只会有一条 active 记录，
// 反复命中只更新触发值，不会刷出重复告警。
type AlarmService struct {
	client *ent.Client
	// webhookURL 非空时，告警触发/解除会向该地址 POST 一条 JSON（CTR-063 预留）。
	// 运行期可热更新（NFR-073），由 webhookMu 保护。
	webhookMu  sync.RWMutex
	webhookURL string
	http       *http.Client
}

// NewAlarmService 创建告警服务（不启用 Webhook）。
func NewAlarmService(client *ent.Client) *AlarmService {
	return &AlarmService{client: client, http: &http.Client{Timeout: 5 * time.Second}}
}

// NewAlarmServiceWithWebhook 创建启用 Webhook 的告警服务。
func NewAlarmServiceWithWebhook(client *ent.Client, webhookURL string) *AlarmService {
	return &AlarmService{client: client, webhookURL: webhookURL, http: &http.Client{Timeout: 5 * time.Second}}
}

// AlarmResponse 是告警的响应体。
type AlarmResponse struct {
	ID         string     `json:"id"`
	RuleCode   string     `json:"rule_code"`
	Device     string     `json:"device"`
	Point      string     `json:"point"`
	Level      string     `json:"level"`
	Message    string     `json:"message,omitempty"`
	Value      string     `json:"value,omitempty"`
	Status     string     `json:"status"`
	FiredAt    time.Time  `json:"fired_at"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Fire 生成或复用一条活跃告警。
func (s *AlarmService) Fire(ctx context.Context, ruleCode, device, point, level, message string, value any) (*AlarmResponse, error) {
	if ruleCode == "" || device == "" || point == "" {
		return nil, &ServiceError{Code: 10001, Message: "告警缺少规则编码/设备/点位"}
	}
	lv := alarm.Level(level)
	if level == "" {
		lv = alarm.LevelWarning
	}
	if err := alarm.LevelValidator(lv); err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的告警级别：" + level}
	}
	valueStr := fmt.Sprintf("%v", value)

	existing, err := s.client.Alarm.Query().
		Where(
			alarm.RuleCodeEQ(ruleCode),
			alarm.DeviceEQ(device),
			alarm.PointEQ(point),
			alarm.StatusEQ(alarm.StatusActive),
		).
		Order(ent.Desc(alarm.FieldFiredAt)).
		First(ctx)
	switch {
	case err == nil:
		// 已有一条活跃告警：只刷新值，不新建、不改首次触发时间。
		updated, err := s.client.Alarm.UpdateOneID(existing.ID).
			SetLevel(lv).
			SetMessage(message).
			SetValue(valueStr).
			Save(ctx)
		if err != nil {
			return nil, err
		}
		return toAlarmResponse(updated), nil
	case !ent.IsNotFound(err):
		return nil, err
	}

	row, err := s.client.Alarm.Create().
		SetRuleCode(ruleCode).
		SetDevice(device).
		SetPoint(point).
		SetLevel(lv).
		SetMessage(message).
		SetValue(valueStr).
		SetStatus(alarm.StatusActive).
		SetFiredAt(time.Now()).
		Save(ctx)
	if err != nil {
		return nil, err
	}

	s.notify("alarm.fired", row)
	return toAlarmResponse(row), nil
}

// Resolve 解除指定规则产生的活跃告警；返回是否确实解除了记录。
//
// 幂等：没有活跃告警时返回 false，不视为错误——条件解除可能重复到达。
func (s *AlarmService) Resolve(ctx context.Context, ruleCode, device, point string) (bool, error) {
	rows, err := s.client.Alarm.Query().
		Where(
			alarm.RuleCodeEQ(ruleCode),
			alarm.DeviceEQ(device),
			alarm.PointEQ(point),
			alarm.StatusEQ(alarm.StatusActive),
		).
		All(ctx)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}

	now := time.Now()
	for _, r := range rows {
		updated, err := s.client.Alarm.UpdateOneID(r.ID).
			SetStatus(alarm.StatusResolved).
			SetResolvedAt(now).
			SetSyncStatus(alarm.SyncStatusPending).
			SetSyncRetryCount(0).
			ClearSyncedAt().
			Save(ctx)
		if err != nil {
			return false, err
		}
		s.notify("alarm.resolved", updated)
	}
	return true, nil
}

// ResolveByID 人工解除一条告警（补登现场已处理但条件位未复位的告警）。
func (s *AlarmService) ResolveByID(ctx context.Context, id string) (*AlarmResponse, error) {
	uid, err := uuid.Parse(id)
	if err != nil {
		return nil, &ServiceError{Code: 10001, Message: "无效的告警ID"}
	}
	cur, err := s.client.Alarm.Get(ctx, uid)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrAlarmNotFound
		}
		return nil, err
	}
	if cur.Status == alarm.StatusResolved {
		return toAlarmResponse(cur), nil
	}

	row, err := s.client.Alarm.UpdateOneID(uid).
		SetStatus(alarm.StatusResolved).
		SetResolvedAt(time.Now()).
		SetSyncStatus(alarm.SyncStatusPending).
		SetSyncRetryCount(0).
		ClearSyncedAt().
		Save(ctx)
	if err != nil {
		return nil, err
	}
	s.notify("alarm.resolved", row)
	return toAlarmResponse(row), nil
}

// AlarmFilter 查询条件。
type AlarmFilter struct {
	// Status 为空表示全部；active / resolved 精确过滤。
	Status string
	Device string
	// Limit 为 0 时取 100，最大 500。
	Limit int
}

// ListAlarms 按触发时间倒序查询告警。
func (s *AlarmService) ListAlarms(ctx context.Context, f AlarmFilter) ([]*AlarmResponse, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	query := s.client.Alarm.Query()
	if f.Status != "" {
		st := alarm.Status(f.Status)
		if err := alarm.StatusValidator(st); err != nil {
			return nil, &ServiceError{Code: 10001, Message: "无效的告警状态：" + f.Status}
		}
		query = query.Where(alarm.StatusEQ(st))
	}
	if f.Device != "" {
		query = query.Where(alarm.DeviceEQ(f.Device))
	}

	rows, err := query.Order(ent.Desc(alarm.FieldFiredAt)).Limit(limit).All(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]*AlarmResponse, 0, len(rows))
	for _, r := range rows {
		out = append(out, toAlarmResponse(r))
	}
	return out, nil
}

// SetWebhook 热更新告警 Webhook 地址（NFR-073）。空字符串表示停止投递。
func (s *AlarmService) SetWebhook(url string) {
	s.webhookMu.Lock()
	s.webhookURL = url
	s.webhookMu.Unlock()
}

// notify 异步投递 Webhook。失败只记日志：通知是附加能力，
// 不能让一次网络故障影响告警本身的落库与解除。
func (s *AlarmService) notify(event string, a *ent.Alarm) {
	s.webhookMu.RLock()
	url := s.webhookURL
	s.webhookMu.RUnlock()
	if url == "" || a == nil {
		return
	}
	payload := map[string]any{
		"event":       event,
		"id":          a.ID.String(),
		"rule_code":   a.RuleCode,
		"device":      a.Device,
		"point":       a.Point,
		"level":       string(a.Level),
		"message":     a.Message,
		"value":       a.Value,
		"status":      string(a.Status),
		"fired_at":    a.FiredAt.Format(time.RFC3339),
		"occurred_at": time.Now().Format(time.RFC3339),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}

	go func() {
		req, err := http.NewRequest(http.MethodPost, s.webhookURL, bytes.NewReader(body))
		if err != nil {
			log.Printf("⚠️  告警 Webhook 请求构造失败: %v", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.http.Do(req)
		if err != nil {
			log.Printf("⚠️  告警 Webhook 投递失败（%s）: %v", event, err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Printf("⚠️  告警 Webhook 返回 %d（%s）", resp.StatusCode, event)
		}
	}()
}

func toAlarmResponse(a *ent.Alarm) *AlarmResponse {
	resp := &AlarmResponse{
		ID:        a.ID.String(),
		RuleCode:  a.RuleCode,
		Device:    a.Device,
		Point:     a.Point,
		Level:     string(a.Level),
		Message:   a.Message,
		Value:     a.Value,
		Status:    string(a.Status),
		FiredAt:   a.FiredAt,
		CreatedAt: a.CreatedAt,
	}
	if !a.ResolvedAt.IsZero() {
		t := a.ResolvedAt
		resp.ResolvedAt = &t
	}
	return resp
}

// ErrAlarmNotFound 目标告警不存在（404）。
var ErrAlarmNotFound = &ServiceError{Code: 40001, Message: "告警不存在"}
