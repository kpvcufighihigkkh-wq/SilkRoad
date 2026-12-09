package sorting

import (
	"strings"
	"testing"
)

func TestParseFile_Valid(t *testing.T) {
	f, err := ParseFile([]byte(`
zones:
  - code: A
    name: A区
    grades: [AAA, AA, " AA1 "]
  - code: B
    name: B区
    grades: [A1]
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(f.Zones) != 2 {
		t.Fatalf("zones = %d", len(f.Zones))
	}
	if f.Zones[0].Grades[2] != "AA1" {
		t.Errorf("grade 未去空白: %q", f.Zones[0].Grades[2])
	}
}

// 名称缺省时用编码，页面仍能展示。
func TestParseFile_DefaultsNameToCode(t *testing.T) {
	f, err := ParseFile([]byte(`
zones:
  - code: A
    grades: [AA]
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.Zones[0].Name != "A" {
		t.Errorf("Name = %q, want A", f.Zones[0].Name)
	}
}

func TestParseFile_RejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"空配置", `zones: []`, "至少需要一个分区"},
		{"缺 code", `zones: [{name: A, grades: [AA]}]`, "缺少 code"},
		{"重复分区", `zones:
  - {code: A, grades: [AA]}
  - {code: A, grades: [A1]}`, "重复"},
		{"等级跨区", `zones:
  - {code: A, grades: [AA]}
  - {code: B, grades: [AA]}`, "同时属于"},
		{"空等级列表", `zones: [{code: A, grades: [" "]}]`, "等级列表为空"},
		{"未知字段", `zone: []`, "解析失败"},
	}
	for _, c := range cases {
		_, err := ParseFile([]byte(c.body))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want error %q, got %v", c.name, c.want, err)
		}
	}
}
