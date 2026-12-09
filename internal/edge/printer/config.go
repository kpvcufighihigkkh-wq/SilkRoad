// Package printer 提供边端标签打印：模板渲染、有界队列、失败重试与状态查询。
//
// 配置单独成文件（EDGE_PRINTER_FILE），与主配置分开：打印机 IP 和标签模板
// 随现场工位变化，改模板不应触碰数据库连接、口令这类启动关键项。
package printer

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// defaultQueueSize 是每台打印机的默认队列长度。
// 一个工位的标签是逐张打印的，64 张足够吸收短暂的网络抖动；
// 再大只会让"设备坏了很久才发现"推迟。
const defaultQueueSize = 64

// defaultPort 是 ZPL 打印机（Zebra 等）的标准 RAW 端口。
const defaultPort = 9100

// File 是打印机配置文件。
type File struct {
	// QueueSize 是每台打印机各自的队列长度，默认 64。
	QueueSize int `yaml:"queue_size"`
	// Printers 是打印机列表，code 全局唯一。
	Printers []Printer `yaml:"printers"`
	// Templates 是标签模板：名称 → Go text/template 源文本。
	//
	// 用内联文本而不是目录：模板随打印机配置一起下发，现场只需维护
	// 一个文件；渲染数据是调用方传入的 JSON 对象，字段写成 {{.Code}}。
	Templates map[string]string `yaml:"templates"`
}

// Printer 是一台打印机的连接与默认行为。
type Printer struct {
	Code string `yaml:"code"`
	// Protocol 目前支持 zpl（默认，ZPL 文本 over TCP 9100）与 raw（原样发送）。
	//
	// Eidos / Macsa 是各自厂商的二进制协议，帧格式需要现场协议文档，
	// 未实现前配置它们会在启动时被明确拒绝，而不是静默发出乱码。
	Protocol string `yaml:"protocol"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	// TimeoutSec 是单次连接+发送的超时，默认 5 秒。
	TimeoutSec int `yaml:"timeout_sec"`
	// Retries 是发送失败后的重试次数（不含首次），默认 2。
	// 打印机断电、换纸这类短时故障靠它自愈；重试仍失败则记入状态。
	Retries int `yaml:"retries"`
	// Template 是默认模板名：Print 未显式指定模板时使用。
	Template string `yaml:"template"`
}

// LoadFile 读取打印机配置。文件不存在直接报错：既然配了
// EDGE_PRINTER_FILE，就说明这台边端应当打印，静默降级会让现场
// 以为标签已经打出来了。
func LoadFile(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取打印机配置 %s 失败: %w", path, err)
	}
	f, err := ParseFile(data)
	if err != nil {
		return nil, fmt.Errorf("打印机配置 %s: %w", path, err)
	}
	return f, nil
}

// ParseFile 严格解析并校验打印机配置，未知键直接报错。
func ParseFile(data []byte) (*File, error) {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("解析失败: %w", err)
	}
	if err := f.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &f, nil
}

// normalizeAndValidate 补齐默认值并做一致性校验。
func (f *File) normalizeAndValidate() error {
	if f.QueueSize == 0 {
		f.QueueSize = defaultQueueSize
	}
	if f.QueueSize < 0 {
		return fmt.Errorf("queue_size 必须为正数，当前为 %d", f.QueueSize)
	}

	for name, body := range f.Templates {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("模板名不能为空")
		}
		if strings.TrimSpace(body) == "" {
			return fmt.Errorf("模板 %s 内容为空", name)
		}
		if _, err := parseTemplate(name, body); err != nil {
			return err
		}
	}

	seen := make(map[string]bool, len(f.Printers))
	for i := range f.Printers {
		p := &f.Printers[i]
		p.Code = strings.TrimSpace(p.Code)
		if p.Code == "" {
			return fmt.Errorf("第 %d 台打印机缺少 code", i+1)
		}
		if seen[p.Code] {
			return fmt.Errorf("打印机 code %s 重复", p.Code)
		}
		seen[p.Code] = true

		if strings.TrimSpace(p.Host) == "" {
			return fmt.Errorf("打印机 %s 缺少 host", p.Code)
		}
		if p.Protocol == "" {
			p.Protocol = "zpl"
		}
		switch p.Protocol {
		case "zpl", "raw":
		default:
			return fmt.Errorf("打印机 %s 的协议 %q 暂不支持（当前仅 zpl/raw；Eidos/Macsa 需要现场协议文档）",
				p.Code, p.Protocol)
		}
		if p.Port == 0 {
			p.Port = defaultPort
		}
		if p.TimeoutSec == 0 {
			p.TimeoutSec = 5
		}
		if p.TimeoutSec < 0 {
			return fmt.Errorf("打印机 %s 的 timeout_sec 必须为正数", p.Code)
		}
		if p.Retries == 0 {
			p.Retries = 2
		}
		if p.Retries < 0 || p.Retries > 10 {
			return fmt.Errorf("打印机 %s 的 retries 必须在 0-10 之间", p.Code)
		}
		if p.Template != "" {
			if _, ok := f.Templates[p.Template]; !ok {
				return fmt.Errorf("打印机 %s 的默认模板 %s 未定义", p.Code, p.Template)
			}
		}
	}
	return nil
}
