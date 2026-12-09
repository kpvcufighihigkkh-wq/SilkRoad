package plc

import (
	"fmt"
	"sync"
	"time"
)

// Rule 是一条点位条件规则（EDGE-003）。
//
// 条件只在"真值发生变化"时产生动作：条件成立→动作 Active=true，
// 条件解除→动作 Active=false。每个轮询周期都触发一次的话，
// 动作消费者会收到大量重复事件，反而无法判断状态边界。
type Rule struct {
	Code    string `yaml:"code" json:"code"`
	Device  string `yaml:"device" json:"device"`
	Point   string `yaml:"point" json:"point"` // 展开后的点地址键
	Op      string `yaml:"op" json:"op"`       // truthy（默认）| eq | ne | gt | ge | lt | le
	Value   any    `yaml:"value" json:"value"`
	Message string `yaml:"message" json:"message"`
	// Action 把规则命中接到业务动作上（EDGE-014）。为空表示只记日志。
	Action *RuleAction `yaml:"action" json:"action,omitempty"`
}

// RuleAction 是规则命中的业务动作。
//
// 支持两类：
//   - doffing：落纱请求位成立时按配置的线体与批次创建一条落纱记录（EDGE-014）；
//   - alarm：条件成立生成阈值告警，解除时一并解除（ADR-16 / CTR-060）。
type RuleAction struct {
	// Type 接受 doffing / alarm；空值等价于不配置动作。
	Type string `yaml:"type" json:"type"`
	// LineNumber 是 spinning_lines.line_number，不是 UUID：
	// 点表由现场维护，写业务编码比写 UUID 更不容易抄错。
	LineNumber string `yaml:"line_number" json:"line_number"`
	// LotNumber 为空时取该线最新 in_progress 批次。
	LotNumber string `yaml:"lot_number" json:"lot_number,omitempty"`
	// Position 是落纱位号（1 起）。
	Position int `yaml:"position" json:"position"`
	// Level 是告警级别（info/warning/critical），仅 alarm 使用；空值取 warning。
	Level string `yaml:"level" json:"level,omitempty"`
}

// RuleAction 支持的取值。
const (
	ActionDoffing = "doffing"
	ActionAlarm   = "alarm"
)

// Action 是规则命中后的动作描述。
type Action struct {
	Rule     string    `json:"rule"`
	Device   string    `json:"device"`
	Point    string    `json:"point"`
	Active   bool      `json:"active"`
	Observed any       `json:"observed"`
	Message  string    `json:"message,omitempty"`
	// Action 是配置里的业务动作绑定；nil 表示只记日志。
	Action *RuleAction `json:"action,omitempty"`
	At     time.Time   `json:"at"`
}

// Engine 按规则求值。并发安全，供采集 goroutine 直接调用。
type Engine struct {
	mu    sync.Mutex
	rules []Rule
	// state 记录每条规则当前是否为真，键为 rule.Code
	state map[string]bool
}

// NewEngine 校验规则并创建引擎。
func NewEngine(rules []Rule) (*Engine, error) {
	e := &Engine{state: make(map[string]bool)}
	if err := e.SetRules(rules); err != nil {
		return nil, err
	}
	return e, nil
}

// SetRules 整体替换规则。已删除规则的状态一并清除：
// 同一条规则先删后加时，残留的"已触发"会让下一次成立不再产生动作。
func (e *Engine) SetRules(rules []Rule) error {
	seen := make(map[string]bool, len(rules))
	for i, r := range rules {
		if r.Code == "" {
			return fmt.Errorf("plc rule #%d: code is required", i+1)
		}
		if seen[r.Code] {
			return fmt.Errorf("plc rule %q duplicated", r.Code)
		}
		seen[r.Code] = true
		if r.Device == "" {
			return fmt.Errorf("plc rule %q: device is required", r.Code)
		}
		if r.Point == "" {
			return fmt.Errorf("plc rule %q: point is required", r.Code)
		}
		switch r.Op {
		case "", "truthy", "eq", "ne", "gt", "ge", "lt", "le":
		default:
			return fmt.Errorf("plc rule %q: unsupported op %q", r.Code, r.Op)
		}
		if r.Action != nil {
			if err := r.Action.validate(r.Code); err != nil {
				return err
			}
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules = append([]Rule(nil), rules...)
	for code := range e.state {
		if !seen[code] {
			delete(e.state, code)
		}
	}
	return nil
}

// validate 校验动作绑定。空 Type 视为未配置，直接放行。
//
// 配置错误必须启动即失败：一条「看起来触发了但什么都没发生」的规则
// 比没有规则更难排查。
func (a *RuleAction) validate(ruleCode string) error {
	switch a.Type {
	case "":
		return nil
	case ActionDoffing:
		if a.LineNumber == "" {
			return fmt.Errorf("plc rule %q: action doffing 需要 line_number", ruleCode)
		}
		if a.Position < 1 {
			return fmt.Errorf("plc rule %q: action doffing 需要 position >= 1", ruleCode)
		}
		return nil
	case ActionAlarm:
		switch a.Level {
		case "", "info", "warning", "critical":
			return nil
		default:
			return fmt.Errorf("plc rule %q: action alarm 的 level 只接受 info/warning/critical", ruleCode)
		}
	default:
		return fmt.Errorf("plc rule %q: unsupported action type %q（目前仅 doffing / alarm）", ruleCode, a.Type)
	}
}

// Evaluate 对一次点表快照求值，返回需要执行的动作。
func (e *Engine) Evaluate(device string, values map[string]any) []Action {
	if len(values) == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	var out []Action
	for _, r := range e.rules {
		if r.Device != device {
			continue
		}
		v, ok := values[r.Point]
		if !ok {
			continue
		}
		hit := match(r, v)
		if e.state[r.Code] == hit {
			continue
		}
		e.state[r.Code] = hit
		out = append(out, Action{
			Rule: r.Code, Device: r.Device, Point: r.Point,
			Active: hit, Observed: v, Message: r.Message, Action: r.Action, At: time.Now(),
		})
	}
	return out
}

func match(r Rule, v any) bool {
	switch r.Op {
	case "", "truthy":
		return truthyNumber(v)
	case "eq":
		return valuesEqual(v, r.Value)
	case "ne":
		return !valuesEqual(v, r.Value)
	case "gt", "ge", "lt", "le":
		a, ok := toFloatOK(v)
		if !ok {
			return false
		}
		b := toFloat(r.Value)
		switch r.Op {
		case "gt":
			return a > b
		case "ge":
			return a >= b
		case "lt":
			return a < b
		default:
			return a <= b
		}
	}
	return false
}
