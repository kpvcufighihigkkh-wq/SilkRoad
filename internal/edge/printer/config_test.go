package printer

import (
	"strings"
	"testing"
)

// 未写的连接参数必须补默认值：现场只写 code/host 也能用。
func TestParseFile_AppliesDefaults(t *testing.T) {
	f, err := ParseFile([]byte(`
templates:
  bobbin: "^XA^FD{{.bobbin_number}}^FS^XZ"
printers:
  - code: p1
    host: 192.168.1.50
    template: bobbin
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.QueueSize != defaultQueueSize {
		t.Errorf("queue_size = %d, want %d", f.QueueSize, defaultQueueSize)
	}
	p := f.Printers[0]
	if p.Protocol != "zpl" {
		t.Errorf("protocol = %q, want zpl", p.Protocol)
	}
	if p.Port != 9100 {
		t.Errorf("port = %d, want 9100", p.Port)
	}
	if p.TimeoutSec != 5 {
		t.Errorf("timeout_sec = %d, want 5", p.TimeoutSec)
	}
	if p.Retries != 2 {
		t.Errorf("retries = %d, want 2", p.Retries)
	}
}

// 同一 code 出现两次会让 Print 选错打印机，必须启动即拒绝。
func TestParseFile_RejectsDuplicateCode(t *testing.T) {
	_, err := ParseFile([]byte(`
printers:
  - { code: p1, host: 10.0.0.1 }
  - { code: p1, host: 10.0.0.2 }
`))
	if err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("want duplicate code error, got %v", err)
	}
}

// 未实现的协议必须在启动时点名拒绝，不能等到现场打印才发现。
func TestParseFile_RejectsUnsupportedProtocol(t *testing.T) {
	_, err := ParseFile([]byte(`
printers:
  - { code: p1, host: 10.0.0.1, protocol: macsa }
`))
	if err == nil || !strings.Contains(err.Error(), "macsa") {
		t.Fatalf("want unsupported protocol error, got %v", err)
	}
}

// 模板里引用不存在的语法应在启动时报错，而不是打出一张空标签。
func TestParseFile_RejectsBadTemplate(t *testing.T) {
	_, err := ParseFile([]byte(`
templates:
  bad: "{{.Code"
printers:
  - { code: p1, host: 10.0.0.1 }
`))
	if err == nil || !strings.Contains(err.Error(), "模板 bad") {
		t.Fatalf("want template parse error, got %v", err)
	}
}

// 打印机引用的默认模板必须存在，否则每张标签都会在运行时失败。
func TestParseFile_RejectsMissingDefaultTemplate(t *testing.T) {
	_, err := ParseFile([]byte(`
printers:
  - { code: p1, host: 10.0.0.1, template: nope }
`))
	if err == nil || !strings.Contains(err.Error(), "未定义") {
		t.Fatalf("want missing template error, got %v", err)
	}
}

// 拼错的键被静默忽略会让现场误以为配置生效，必须拒绝。
func TestParseFile_RejectsUnknownField(t *testing.T) {
	_, err := ParseFile([]byte(`
printer:
  - { code: p1, host: 10.0.0.1 }
`))
	if err == nil {
		t.Fatal("unknown field should be rejected")
	}
}
