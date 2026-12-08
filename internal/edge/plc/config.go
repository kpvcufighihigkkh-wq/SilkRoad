// Package plc 是边端的 PLC 数据采集链路（EDGE-001 ~ EDGE-006）。
//
// 设计目标与限制：
//   - 点表由配置文件声明，不写死在代码里（EDGE-002）
//   - 支持 S7 直连与仿真两种协议；同一进程可接多台 PLC（EDGE-004）
//   - 断线后指数退避重连（EDGE-005），不会像 V2 那样原地无限重试
//   - 读取结果先入内存队列，业务层异步消费（EDGE-006）
//   - 规则引擎把点位条件翻译成动作（EDGE-003），规则同样来自配置
package plc

import (
	"fmt"
	"sort"
	"strings"
)

// DeviceConfig 是一台 PLC 的连接与点表配置。
type DeviceConfig struct {
	Code     string `yaml:"code" json:"code"`
	Model    string `yaml:"model" json:"model"`
	Host     string `yaml:"host" json:"host"`
	Port     int    `yaml:"port" json:"port"`
	Rack     int    `yaml:"rack" json:"rack"`
	Slot     int    `yaml:"slot" json:"slot"`
	Protocol string `yaml:"protocol" json:"protocol"` // s7（默认）| simulation

	// ReadBlocks 是只关心字节变化的块（无字段语义）。
	ReadBlocks []ReadBlock `yaml:"read_blocks" json:"read_blocks"`
	// PollGroups 是"按块读 + 按字段解释"的声明式点表。
	PollGroups []PollGroup `yaml:"poll_groups" json:"poll_groups"`
}

// ReadBlock 是一段原始字节区。
type ReadBlock struct {
	DB    int    `yaml:"db" json:"db"`
	Start int    `yaml:"start" json:"start"`
	Size  int    `yaml:"size" json:"size"`
	Tag   string `yaml:"tag" json:"tag"`
}

// PollGroup 是按固定周期读取的连续数据块及其字段布局。
type PollGroup struct {
	Name       string  `yaml:"name" json:"name"`
	IntervalMs int     `yaml:"interval_ms" json:"interval_ms"`
	DB         int     `yaml:"db" json:"db"`
	Start      int     `yaml:"start" json:"start"`
	Length     int     `yaml:"length" json:"length"`
	Points     []Point `yaml:"points" json:"points"`
	// Repeat 描述"同一个块在 DB 内重复 N 次"的布局（如 N 个机位）。
	Repeat *Repeat `yaml:"repeat" json:"repeat"`
}

// Repeat 是重复块布局。
type Repeat struct {
	Count  int    `yaml:"count" json:"count"`
	Stride int    `yaml:"stride" json:"stride"`
	Sides  *Sides `yaml:"sides" json:"sides"`
}

// Sides 是双胞胎机位左右两侧的起始偏移。
type Sides struct {
	Left  SideOffset `yaml:"left" json:"left"`
	Right SideOffset `yaml:"right" json:"right"`
}

type SideOffset struct {
	Offset int `yaml:"offset" json:"offset"`
}

// Point 是数据块内的一个字段。
type Point struct {
	Name      string `yaml:"name" json:"name"`
	Offset    int    `yaml:"offset" json:"offset"`
	Type      string `yaml:"type" json:"type"` // bool/uint8/int8/uint16/int16/uint32/int32/float32/float64/string
	Length    int    `yaml:"length" json:"length"`
	Bit       int    `yaml:"bit" json:"bit"`
	Direction string `yaml:"direction" json:"direction"`
}

// PointAddress 是展开后的一个具体读取地址。
type PointAddress struct {
	Group  string
	DB     int
	Winder int // 1-based；非重复布局为 0
	Side   string
	Field  string
	Offset int
	Type   string
	Length int
	Bit    int
}

// Key 返回稳定标识，与 /v1/edge/plc/values 的键一致。
func (p PointAddress) Key() string {
	if p.Winder == 0 {
		return fmt.Sprintf("%s/%s", p.Group, p.Field)
	}
	if p.Side == "" {
		return fmt.Sprintf("%s/W%d/%s", p.Group, p.Winder, p.Field)
	}
	return fmt.Sprintf("%s/W%d/%s/%s", p.Group, p.Winder, p.Side, p.Field)
}

// ExpandPoints 展开一个设备的全部点地址。
func ExpandPoints(d *DeviceConfig) []PointAddress {
	var out []PointAddress
	for _, g := range d.PollGroups {
		out = append(out, ExpandGroup(g)...)
	}
	return out
}

// ExpandGroup 展开单个分组。
func ExpandGroup(g PollGroup) []PointAddress {
	var out []PointAddress
	if g.Repeat == nil {
		for _, p := range g.Points {
			out = append(out, PointAddress{
				Group: g.Name, DB: g.DB, Field: p.Name, Offset: p.Offset,
				Type: p.Type, Length: p.Length, Bit: p.Bit,
			})
		}
		return out
	}

	if g.Repeat.Sides == nil {
		for i := 0; i < g.Repeat.Count; i++ {
			base := i * g.Repeat.Stride
			for _, p := range g.Points {
				out = append(out, PointAddress{
					Group: g.Name, DB: g.DB, Winder: i + 1,
					Field: p.Name, Offset: base + p.Offset,
					Type: p.Type, Length: p.Length, Bit: p.Bit,
				})
			}
		}
		return out
	}

	for i := 0; i < g.Repeat.Count; i++ {
		base := i * g.Repeat.Stride
		for _, side := range []struct {
			name   string
			offset int
		}{{"left", g.Repeat.Sides.Left.Offset}, {"right", g.Repeat.Sides.Right.Offset}} {
			for _, p := range g.Points {
				out = append(out, PointAddress{
					Group: g.Name, DB: g.DB, Winder: i + 1, Side: side.name,
					Field: p.Name, Offset: base + side.offset + p.Offset,
					Type: p.Type, Length: p.Length, Bit: p.Bit,
				})
			}
		}
	}
	return out
}

// BlockLength 返回一个分组需要读取的字节数。
func (g PollGroup) BlockLength() int {
	if g.Length > 0 {
		return g.Length
	}
	if g.Repeat != nil && g.Repeat.Count > 0 && g.Repeat.Stride > 0 {
		return g.Repeat.Count * g.Repeat.Stride
	}
	return 0
}

// FieldWidth 返回字段占用的字节数。
func FieldWidth(typ string, length int) int {
	switch typ {
	case "bool", "byte", "uint8", "int8":
		return 1
	case "int16", "uint16":
		return 2
	case "int32", "uint32", "float32":
		return 4
	case "float64":
		return 8
	case "string":
		return length
	default:
		return 0
	}
}

// validateDevice 在装配前拒绝明显错误的点表。
//
// 不校验的代价不是"读错了再改"，而是启动后台安静地越界读一块无关内存，
// 或者某个字段永远解码失败只留下日志。这类错误在现场极难定位。
func validateDevice(d DeviceConfig) error {
	if strings.TrimSpace(d.Code) == "" {
		return fmt.Errorf("plc: device code is required")
	}
	if d.Protocol == "" {
		d.Protocol = "s7"
	}
	switch d.Protocol {
	case "s7":
		if strings.TrimSpace(d.Host) == "" {
			return fmt.Errorf("plc %s: host is required", d.Code)
		}
		if d.Port <= 0 {
			return fmt.Errorf("plc %s: port must be > 0", d.Code)
		}
	case "simulation":
	default:
		return fmt.Errorf("plc %s: unsupported protocol %q", d.Code, d.Protocol)
	}
	if len(d.ReadBlocks) == 0 && len(d.PollGroups) == 0 {
		return fmt.Errorf("plc %s: no read_blocks or poll_groups", d.Code)
	}

	for i := range d.ReadBlocks {
		b := d.ReadBlocks[i]
		if b.DB <= 0 {
			return fmt.Errorf("plc %s: read_block %q has invalid db %d", d.Code, b.Tag, b.DB)
		}
		if b.Size <= 0 {
			return fmt.Errorf("plc %s: read_block %q has invalid size %d", d.Code, b.Tag, b.Size)
		}
		if b.Start < 0 {
			return fmt.Errorf("plc %s: read_block %q has negative start", d.Code, b.Tag)
		}
	}

	groupNames := make(map[string]bool)
	for i := range d.PollGroups {
		g := d.PollGroups[i]
		if g.Name == "" {
			return fmt.Errorf("plc %s: poll_group #%d has empty name", d.Code, i+1)
		}
		if groupNames[g.Name] {
			return fmt.Errorf("plc %s: poll_group %q duplicated", d.Code, g.Name)
		}
		groupNames[g.Name] = true
		if g.DB <= 0 {
			return fmt.Errorf("plc %s: poll_group %q has invalid db %d", d.Code, g.Name, g.DB)
		}
		if g.Start < 0 {
			return fmt.Errorf("plc %s: poll_group %q has negative start", d.Code, g.Name)
		}
		length := g.BlockLength()
		if length <= 0 {
			return fmt.Errorf("plc %s: poll_group %q has zero length", d.Code, g.Name)
		}
		if g.IntervalMs < 0 {
			return fmt.Errorf("plc %s: poll_group %q has negative interval", d.Code, g.Name)
		}
		if g.Repeat != nil {
			if g.Repeat.Count <= 0 || g.Repeat.Stride <= 0 {
				return fmt.Errorf("plc %s: poll_group %q repeat requires count>0 and stride>0", d.Code, g.Name)
			}
			if g.Length > 0 && g.Repeat.Count*g.Repeat.Stride != g.Length {
				return fmt.Errorf("plc %s: poll_group %q length %d != repeat %d*%d",
					d.Code, g.Name, g.Length, g.Repeat.Count, g.Repeat.Stride)
			}
		}
		names := make(map[string]bool)
		for _, p := range g.Points {
			if p.Name == "" {
				return fmt.Errorf("plc %s: poll_group %q has unnamed point", d.Code, g.Name)
			}
			if names[p.Name] {
				return fmt.Errorf("plc %s: poll_group %q point %q duplicated", d.Code, g.Name, p.Name)
			}
			names[p.Name] = true
			if p.Offset < 0 {
				return fmt.Errorf("plc %s: point %s/%s has negative offset", d.Code, g.Name, p.Name)
			}
			w := FieldWidth(p.Type, p.Length)
			if w == 0 {
				return fmt.Errorf("plc %s: point %s/%s has unsupported type %q", d.Code, g.Name, p.Name, p.Type)
			}
			if p.Type == "string" && p.Length <= 0 {
				return fmt.Errorf("plc %s: point %s/%s string length must be > 0", d.Code, g.Name, p.Name)
			}
			if p.Type == "bool" && (p.Bit < 0 || p.Bit > 7) {
				return fmt.Errorf("plc %s: point %s/%s bit %d out of range", d.Code, g.Name, p.Name, p.Bit)
			}
		}
		// 每个展开后的字段都必须落在分组读取范围内
		for _, p := range ExpandGroup(g) {
			if p.Offset+w(p) > length {
				return fmt.Errorf("plc %s: point %s offset %d exceeds group length %d",
					d.Code, p.Key(), p.Offset, length)
			}
		}
	}
	return nil
}

func w(p PointAddress) int { return FieldWidth(p.Type, p.Length) }

// ValidateDevices 校验整份设备表，按设备编码排序返回第一个错误。
func ValidateDevices(devices []DeviceConfig) error {
	seen := make(map[string]bool)
	for _, d := range devices {
		if seen[d.Code] {
			return fmt.Errorf("plc: device code %q duplicated", d.Code)
		}
		seen[d.Code] = true
		if err := validateDevice(d); err != nil {
			return err
		}
	}
	return nil
}

// SortDevices 按编码排序，保证状态输出与启动日志顺序稳定。
func SortDevices(devices []DeviceConfig) {
	sort.Slice(devices, func(i, j int) bool { return devices[i].Code < devices[j].Code })
}
