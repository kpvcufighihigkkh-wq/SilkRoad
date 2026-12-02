package main

import (
	"path/filepath"
	"testing"
)

// DATABASE_PATH 直接交给 sql.Open("sqlite", ...)，modernc 驱动同时接受普通文件
// 路径与 SQLite URI（file: 前缀 + ?_pragma 查询参数）。密码文件必须落在真正的
// 数据库目录里：直接对原始串取 filepath.Dir 会把 "file:" 当成目录名，
// 在宿主/容器里凭空造出一个名为 "file:" 的目录。
func TestDataDirForDatabasePath(t *testing.T) {
	tests := []struct {
		name   string
		dbPath string
		want   string
	}{
		{"普通相对路径", "./edge.db", "."},
		{"普通路径带目录", filepath.Join("data", "edge.db"), "data"},
		{"file 前缀相对路径", "file:edge.db", "."},
		{"file 前缀 + 查询参数", "file:edge.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", "."},
		{"无 file 前缀但有查询参数", "data/edge.db?_pragma=busy_timeout(5000)", "data"},
		{"file 前缀绝对路径", "file:/var/lib/igh/edge.db?mode=rwc", filepath.Dir("/var/lib/igh/edge.db")},
		{"内存库不落盘", "file::memory:?cache=shared", ""},
		{"命名内存库不落盘", "file:memdb1?mode=memory&cache=shared", ""},
		{"裸内存库不落盘", ":memory:", ""},
		{"空串不落盘", "", ""},
		{"首尾空白被忽略", "  file:data/edge.db?mode=rwc  ", "data"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := dataDirForDatabasePath(tt.dbPath); got != tt.want {
				t.Fatalf("dataDirForDatabasePath(%q) = %q, want %q", tt.dbPath, got, tt.want)
			}
		})
	}
}
