package sorting

import (
	"strings"
	"testing"
)

func testService(t *testing.T) *Service {
	t.Helper()
	f, err := ParseFile([]byte(`
zones:
  - {code: A, name: A区, grades: [AAA, AA]}
  - {code: B, name: B区, grades: [AA1, A1]}
  - {code: C, name: C区, grades: [A]}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	svc, err := NewService(f)
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

func TestService_Decide(t *testing.T) {
	svc := testService(t)
	cases := map[string]string{"AAA": "A", "AA": "A", "AA1": "B", "A1": "B", "A": "C"}
	for grade, want := range cases {
		got, err := svc.Decide(grade)
		if err != nil {
			t.Fatalf("%s: %v", grade, err)
		}
		if got.ZoneCode != want {
			t.Errorf("%s: zone = %s, want %s", grade, got.ZoneCode, want)
		}
	}
}

// 未定义等级与未判级必须报错：默认送进某个区等于让异常品混进良品。
func TestService_DecideRejectsUnmapped(t *testing.T) {
	svc := testService(t)

	if _, err := svc.Decide(""); err == nil || !strings.Contains(err.Error(), "尚未判级") {
		t.Fatalf("empty grade: %v", err)
	}
	if _, err := svc.Decide("ZZZ"); err == nil || !strings.Contains(err.Error(), "未配置") {
		t.Fatalf("unknown grade: %v", err)
	}
}

func TestNewService_RejectsEmpty(t *testing.T) {
	if _, err := NewService(nil); err == nil {
		t.Fatal("nil file should be rejected")
	}
	if _, err := NewService(&File{}); err == nil {
		t.Fatal("empty zones should be rejected")
	}
}
