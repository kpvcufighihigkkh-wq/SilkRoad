package plc

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// File 是 PLC 采集配置文件的根结构（EDGE-002）。
//
// 与边端主配置分开：点表会随现场机械布局变化，改它不应触碰
// 数据库连接、口令这类启动关键项。
type File struct {
	Devices []DeviceConfig `yaml:"devices"`
	Rules   []Rule         `yaml:"rules"`
	// QueueSize 是内存缓冲容量，0 时取默认 256（EDGE-006）。
	QueueSize int `yaml:"queue_size"`
}

// LoadFile 读取并校验 PLC 配置文件。
//
// 校验在加载期一次做完：点表错误必须在启动时暴露，而不是运行中
// 逐个字段打印解码失败的日志。
func LoadFile(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 PLC 配置 %s 失败: %w", path, err)
	}
	f, err := ParseFile(data)
	if err != nil {
		return nil, fmt.Errorf("PLC 配置 %s: %w", path, err)
	}
	return f, nil
}

// ParseFile 解析并校验 PLC 配置内容。
func ParseFile(data []byte) (*File, error) {
	var f File
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	if err := ValidateDevices(f.Devices); err != nil {
		return nil, err
	}
	if err := validateRules(&f); err != nil {
		return nil, err
	}
	if f.QueueSize < 0 {
		return nil, fmt.Errorf("queue_size must be >= 0")
	}
	return &f, nil
}

// validateRules 校验规则必须指向真实存在的展开点位。
//
// 指向不存在的点位时规则永远不成立，现场只会看到"配了规则却不触发"，
// 这类问题在没有校验时几乎只能靠翻配置逐条比对。
func validateRules(f *File) error {
	if len(f.Rules) == 0 {
		return nil
	}
	points := make(map[string]map[string]bool, len(f.Devices))
	for i := range f.Devices {
		set := make(map[string]bool)
		for _, p := range ExpandPoints(&f.Devices[i]) {
			set[p.Key()] = true
		}
		points[f.Devices[i].Code] = set
	}
	for _, r := range f.Rules {
		set, ok := points[r.Device]
		if !ok {
			return fmt.Errorf("plc rule %q: device %q not found", r.Code, r.Device)
		}
		if !set[r.Point] {
			return fmt.Errorf("plc rule %q: point %q not found on device %q", r.Code, r.Point, r.Device)
		}
	}
	return nil
}
