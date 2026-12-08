package plc

import (
	"strings"
	"testing"
)

// EDGE-002：点表必须能完整走 YAML 加载与校验，规则指向的点位必须真实存在。
func TestParseFile(t *testing.T) {
	yml := `
queue_size: 64
devices:
  - code: winder-01
    host: 10.0.0.10
    port: 102
    rack: 0
    slot: 1
    poll_groups:
      - name: status
        interval_ms: 200
        db: 1
        start: 0
        length: 4
        points:
          - { name: Alarm, offset: 0, type: bool, bit: 0 }
          - { name: Count, offset: 2, type: uint16 }
rules:
  - code: ALARM-1
    device: winder-01
    point: status/Alarm
    op: truthy
    message: 卡丝
`
	f, err := ParseFile([]byte(yml))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(f.Devices) != 1 || f.QueueSize != 64 || len(f.Rules) != 1 {
		t.Fatalf("解析结果不符: %+v", f)
	}

	// 规则指向不存在的点位必须拒绝
	bad := strings.Replace(yml, "point: status/Alarm", "point: status/NoSuch", 1)
	if _, err := ParseFile([]byte(bad)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("不存在点位应报错，got %v", err)
	}

	// 规则指向不存在的设备同样拒绝
	bad = strings.Replace(yml, "device: winder-01\n    point", "device: ghost\n    point", 1)
	if _, err := ParseFile([]byte(bad)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("不存在设备应报错，got %v", err)
	}
}
