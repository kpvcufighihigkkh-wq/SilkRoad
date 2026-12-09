package retention

import (
	"strings"
	"testing"
)

func TestParseFile_Defaults(t *testing.T) {
	f, err := ParseFile([]byte(""))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.DefaultDays != defaultDays {
		t.Errorf("DefaultDays = %d, want %d", f.DefaultDays, defaultDays)
	}
	if !f.vacuumEnabled() {
		t.Error("vacuum 默认应开启")
	}
	if got := f.daysFor("bobbins"); got != defaultDays {
		t.Errorf("bobbins days = %d, want %d", got, defaultDays)
	}
}

func TestParseFile_PerTypeOverrideAndZeroKeepsForever(t *testing.T) {
	f, err := ParseFile([]byte(`
default_days: 10
vacuum: false
tables:
  pallets: 90
  doffings: 0
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.vacuumEnabled() {
		t.Error("vacuum 显式 false 应生效")
	}
	if got := f.daysFor("pallets"); got != 90 {
		t.Errorf("pallets days = %d, want 90", got)
	}
	if got := f.daysFor("doffings"); got != 0 {
		t.Errorf("doffings days = %d, want 0（永不清理）", got)
	}
	if got := f.daysFor("bobbins"); got != 10 {
		t.Errorf("bobbins days = %d, want default_days 10", got)
	}
}

// 表名拼错会让清理静默失效，必须启动即拒绝。
func TestParseFile_RejectsUnknownTable(t *testing.T) {
	_, err := ParseFile([]byte(`
tables:
  bobbin: 30
`))
	if err == nil || !strings.Contains(err.Error(), "bobbin") {
		t.Fatalf("want unknown table error, got %v", err)
	}
}

func TestParseFile_RejectsNegativeDays(t *testing.T) {
	if _, err := ParseFile([]byte("default_days: -1\n")); err == nil {
		t.Fatal("negative default_days should be rejected")
	}
	if _, err := ParseFile([]byte("tables:\n  bobbins: -3\n")); err == nil {
		t.Fatal("negative table days should be rejected")
	}
}
