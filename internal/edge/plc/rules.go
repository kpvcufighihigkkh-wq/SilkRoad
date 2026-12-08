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
}

// Action 是规则命中后的动作描述。
type Action struct {
	Rule     string    `json:"rule"`
	Device   string    `json:"device"`
	Point    string    `json:"point"`
	Active   bool      `json:"active"`
	Observed any       `json:"observed"`
	Message  string    `json:"message,omitempty"`
	At       time.Time `json:"at"`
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
			Active: hit, Observed: v, Message: r.Message, At: time.Now(),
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
