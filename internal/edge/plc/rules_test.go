package plc

import (
	"strings"
	"testing"
)

func TestEngine_RisingAndFallingEdge(t *testing.T) {
	e, err := NewEngine([]Rule{
		{Code: "ALARM-1", Device: "d1", Point: "status/Alarm", Op: "truthy", Message: "卡丝"},
	})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	// 首次成立：产生 Active=true
	acts := e.Evaluate("d1", map[string]any{"status/Alarm": true})
	if len(acts) != 1 || !acts[0].Active || acts[0].Rule != "ALARM-1" || acts[0].Message != "卡丝" {
		t.Fatalf("want one active action, got %+v", acts)
	}
	// 持续成立：不重复触发
	if acts := e.Evaluate("d1", map[string]any{"status/Alarm": true}); len(acts) != 0 {
		t.Fatalf("持续成立不应重复触发: %+v", acts)
	}
	// 解除：产生 Active=false
	acts = e.Evaluate("d1", map[string]any{"status/Alarm": false})
	if len(acts) != 1 || acts[0].Active {
		t.Fatalf("want one cleared action, got %+v", acts)
	}
	// 其他设备与缺失点位不参与
	if acts := e.Evaluate("d2", map[string]any{"status/Alarm": true}); len(acts) != 0 {
		t.Fatalf("其他设备不应触发: %+v", acts)
	}
	if acts := e.Evaluate("d1", map[string]any{"status/Other": true}); len(acts) != 0 {
		t.Fatalf("缺失点位不应触发: %+v", acts)
	}
}

func TestEngine_Operators(t *testing.T) {
	cases := []struct {
		op    string
		value any
		input any
		want  bool
	}{
		{"eq", 5, int16(5), true},
		{"eq", 5, int16(6), false},
		{"ne", 5, int16(6), true},
		{"gt", 5, int16(6), true},
		{"gt", 5, int16(5), false},
		{"ge", 5, int16(5), true},
		{"lt", 5, int16(4), true},
		{"le", 5, int16(5), true},
		{"truthy", nil, uint16(2), true},
		{"truthy", nil, uint16(0), false},
	}
	for _, c := range cases {
		e, err := NewEngine([]Rule{{Code: "R", Device: "d", Point: "p/x", Op: c.op, Value: c.value}})
		if err != nil {
			t.Fatalf("%s: %v", c.op, err)
		}
		acts := e.Evaluate("d", map[string]any{"p/x": c.input})
		got := len(acts) == 1 && acts[0].Active
		if got != c.want {
			t.Fatalf("op %s value %v input %v: got %v want %v", c.op, c.value, c.input, got, c.want)
		}
	}
}

func TestEngine_Validation(t *testing.T) {
	cases := []struct {
		rules []Rule
		want  string
	}{
		{[]Rule{{Device: "d", Point: "p"}}, "code is required"},
		{[]Rule{{Code: "a", Point: "p"}}, "device is required"},
		{[]Rule{{Code: "a", Device: "d"}}, "point is required"},
		{[]Rule{{Code: "a", Device: "d", Point: "p", Op: "like"}}, "unsupported op"},
		{[]Rule{{Code: "a", Device: "d", Point: "p"}, {Code: "a", Device: "d", Point: "p"}}, "duplicated"},
		{[]Rule{{Code: "a", Device: "d", Point: "p", Action: &RuleAction{Type: "unknown"}}}, "unsupported action"},
		{[]Rule{{Code: "a", Device: "d", Point: "p", Action: &RuleAction{Type: "doffing", Position: 1}}}, "line_number"},
		{[]Rule{{Code: "a", Device: "d", Point: "p", Action: &RuleAction{Type: "doffing", LineNumber: "L1"}}}, "position"},
	}
	for _, c := range cases {
		_, err := NewEngine(c.rules)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("want error %q, got %v", c.want, err)
		}
	}
}

// 动作绑定必须随判定结果一起带出，消费者才能据此执行（EDGE-014）。
func TestEngine_CarriesActionBinding(t *testing.T) {
	binding := &RuleAction{Type: ActionDoffing, LineNumber: "LINE-A", LotNumber: "LOT-1", Position: 2}
	e, err := NewEngine([]Rule{{
		Code: "DOFF-1", Device: "d", Point: "status/DoffRequest", Action: binding,
	}})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	acts := e.Evaluate("d", map[string]any{"status/DoffRequest": true})
	if len(acts) != 1 || acts[0].Action == nil {
		t.Fatalf("want one action with binding, got %+v", acts)
	}
	if got := acts[0].Action; got.Type != ActionDoffing || got.LineNumber != "LINE-A" ||
		got.LotNumber != "LOT-1" || got.Position != 2 {
		t.Fatalf("binding = %+v", got)
	}
}

// 规则先删后加时，残留的"已触发"会让下一次成立不再产生动作。
func TestEngine_SetRulesResetsRemovedState(t *testing.T) {
	rule := Rule{Code: "R", Device: "d", Point: "p/x"}
	e, err := NewEngine([]Rule{rule})
	if err != nil {
		t.Fatal(err)
	}
	if acts := e.Evaluate("d", map[string]any{"p/x": true}); len(acts) != 1 {
		t.Fatalf("首次成立应触发: %+v", acts)
	}
	if err := e.SetRules(nil); err != nil {
		t.Fatal(err)
	}
	if err := e.SetRules([]Rule{rule}); err != nil {
		t.Fatal(err)
	}
	if acts := e.Evaluate("d", map[string]any{"p/x": true}); len(acts) != 1 {
		t.Fatalf("规则重新加入后应再次触发: %+v", acts)
	}
}
