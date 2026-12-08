package plc

import (
	"strings"
	"testing"
)

func winderDevice() DeviceConfig {
	return DeviceConfig{
		Code: "winder-01", Host: "10.0.0.10", Port: 102,
		PollGroups: []PollGroup{
			{
				Name: "status", DB: 1, Start: 0, Length: 4,
				Points: []Point{
					{Name: "Alarm", Offset: 0, Type: "bool", Bit: 0},
					{Name: "Count", Offset: 2, Type: "uint16"},
				},
			},
			{
				Name: "winder_data", DB: 2, Start: 0, Length: 8,
				Repeat: &Repeat{
					Count: 1, Stride: 8,
					Sides: &Sides{Left: SideOffset{0}, Right: SideOffset{4}},
				},
				Points: []Point{{Name: "Speed", Offset: 0, Type: "int16"}},
			},
		},
	}
}

func TestExpandGroup_NoRepeat(t *testing.T) {
	dev := winderDevice()
	keys := make([]string, 0)
	for _, p := range ExpandPoints(&dev) {
		keys = append(keys, p.Key())
	}
	want := []string{
		"status/Alarm", "status/Count",
		"winder_data/W1/left/Speed", "winder_data/W1/right/Speed",
	}
	for _, k := range want {
		found := false
		for _, g := range keys {
			if g == k {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("缺少点位 %s，实际 %v", k, keys)
		}
	}
}

func TestExpandGroup_SingleSide(t *testing.T) {
	g := PollGroup{
		Name: "g", DB: 1, Start: 0, Length: 4,
		Repeat: &Repeat{Count: 2, Stride: 2},
		Points: []Point{{Name: "V", Offset: 0, Type: "uint16"}},
	}
	pts := ExpandGroup(g)
	if len(pts) != 2 || pts[1].Key() != "g/W2/V" || pts[1].Offset != 2 {
		t.Fatalf("单面重复展开不正确: %+v", pts)
	}
}

func TestValidateDevice(t *testing.T) {
	if err := ValidateDevices([]DeviceConfig{winderDevice()}); err != nil {
		t.Fatalf("合法点表被拒: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*DeviceConfig)
		want string
	}{
		{"空编码", func(d *DeviceConfig) { d.Code = "" }, "code is required"},
		{"缺主机", func(d *DeviceConfig) { d.Host = "" }, "host is required"},
		{"端口非法", func(d *DeviceConfig) { d.Port = 0 }, "port must be > 0"},
		{"无分组", func(d *DeviceConfig) { d.PollGroups = nil }, "no read_blocks or poll_groups"},
		{"DB非法", func(d *DeviceConfig) { d.PollGroups[0].DB = 0 }, "invalid db"},
		{"长度为零", func(d *DeviceConfig) { d.PollGroups[0].Length = 0 }, "zero length"},
		{"字段越界", func(d *DeviceConfig) { d.PollGroups[0].Points[1].Offset = 3 }, "exceeds group length"},
		{"类型不支持", func(d *DeviceConfig) { d.PollGroups[0].Points[0].Type = "long" }, "unsupported type"},
		{"重复字段", func(d *DeviceConfig) { d.PollGroups[0].Points[1].Name = "Alarm" }, "duplicated"},
		{"repeat长度不一致", func(d *DeviceConfig) { d.PollGroups[1].Length = 9 }, "!="},
		{"协议不支持", func(d *DeviceConfig) { d.Protocol = "mqtt" }, "unsupported protocol"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := winderDevice()
			c.mut(&d)
			err := ValidateDevices([]DeviceConfig{d})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}

	if err := ValidateDevices([]DeviceConfig{winderDevice(), winderDevice()}); err == nil {
		t.Fatal("重复设备编码应报错")
	}
}
