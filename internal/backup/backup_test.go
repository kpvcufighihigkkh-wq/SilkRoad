package backup

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 只清理本程序命名的过期文件：其它角色、手工放入的文件必须保留。
func TestPruneBackupsRemovesOnlyOldGeneratedFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	old := filepath.Join(dir, "center-20200101-000000.dump")
	fresh := filepath.Join(dir, "center-20261209-000000.dump")
	otherKind := filepath.Join(dir, "edge-20200101-000000.db")
	manual := filepath.Join(dir, "notes.txt")
	for _, p := range []string{old, fresh, otherKind, manual} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := PruneBackups(dir, KindCenter, now, 30)
	if err != nil {
		t.Fatalf("PruneBackups: %v", err)
	}
	if len(removed) != 1 || removed[0] != old {
		t.Fatalf("removed = %v, want [%s]", removed, old)
	}
	for _, p := range []string{fresh, otherKind, manual} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s 不应被删除: %v", p, err)
		}
	}
}

// 边端备份必须是一致副本：能打开、能读出备份前的数据。
func TestSQLiteBackupCreatesConsistentCopy(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "edge.db")

	db, err := sql.Open("sqlite", source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t (v) VALUES ('hello')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cfg := &Config{
		Kind:   KindEdge,
		Source: source,
		Dir:    filepath.Join(dir, "backups"),
		Now:    func() time.Time { return now },
	}
	res, err := cfg.Backup(context.Background())
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	want := filepath.Join(dir, "backups", "edge-20261209-120000.db")
	if res.Path != want {
		t.Fatalf("path = %s, want %s", res.Path, want)
	}
	if res.Bytes == 0 {
		t.Fatal("备份文件为空")
	}

	copyDB, err := sql.Open("sqlite", res.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	var v string
	if err := copyDB.QueryRow(`SELECT v FROM t WHERE id = 1`).Scan(&v); err != nil || v != "hello" {
		t.Fatalf("副本数据异常: v=%q err=%v", v, err)
	}
}

// 中心端备份：口令走环境变量，DSN 本身不进 argv；成功后调用 pg_restore 校验。
func TestPostgresBackupBuildsSafeArgs(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	var calls []string
	var dumpEnv []string
	var dumpArgs []string
	runner := func(_ context.Context, name string, args []string, env []string) ([]byte, error) {
		calls = append(calls, name)
		if name == "dump" {
			dumpArgs, dumpEnv = args, env
			// 模拟 pg_dump 生成了文件。
			for i, a := range args {
				if a == "--file" && i+1 < len(args) {
					if err := os.WriteFile(args[i+1], []byte("dump"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		return nil, nil
	}

	cfg := &Config{
		Kind:      KindCenter,
		Source:    "postgres://igh:secret@db.local:5433/igh?sslmode=disable",
		Dir:       dir,
		Now:       func() time.Time { return now },
		PgDump:    "dump",
		PgRestore: "restore",
		Run:       runner,
	}
	res, err := cfg.Backup(context.Background())
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if len(calls) != 2 || calls[0] != "dump" || calls[1] != "restore" {
		t.Fatalf("调用顺序 = %v, want [dump restore]", calls)
	}
	if res.Path != filepath.Join(dir, "center-20261209-120000.dump") {
		t.Errorf("path = %s", res.Path)
	}
	joined := strings.Join(dumpArgs, " ")
	for _, want := range []string{"-h db.local", "-p 5433", "-U igh", "-d igh"} {
		if !strings.Contains(joined, want) {
			t.Errorf("pg_dump 参数缺少 %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "secret") {
		t.Error("口令不得出现在命令行参数中")
	}
	env := strings.Join(dumpEnv, " ")
	if !strings.Contains(env, "PGPASSWORD=secret") || !strings.Contains(env, "PGSSLMODE=disable") {
		t.Errorf("环境变量异常: %v", dumpEnv)
	}
}

// pg_dump 失败时不得留下残缺文件。
func TestPostgresBackupRemovesPartialFileOnDumpFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{
		Kind:   KindCenter,
		Source: "postgres://igh:secret@db.local:5432/igh",
		Dir:    dir,
		Now:    func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		Run: func(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
			for i, a := range args {
				if a == "--file" && i+1 < len(args) {
					_ = os.WriteFile(args[i+1], []byte("partial"), 0o600)
				}
			}
			return []byte("boom"), errors.New("exit 1")
		},
	}
	if _, err := cfg.Backup(context.Background()); err == nil {
		t.Fatal("pg_dump 失败必须返回错误")
	}
	if _, err := os.Stat(filepath.Join(dir, "center-20261209-120000.dump")); !os.IsNotExist(err) {
		t.Fatalf("残缺备份文件必须删除，stat err = %v", err)
	}
}

// 校验失败（pg_restore 无法读出目录）同样删除文件并报错。
func TestPostgresBackupRemovesFileOnVerifyFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{
		Kind:   KindCenter,
		Source: "postgres://igh:secret@db.local:5432/igh",
		Dir:    dir,
		Now:    func() time.Time { return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) },
		Run: func(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
			if name == "pg_dump" {
				for i, a := range args {
					if a == "--file" && i+1 < len(args) {
						_ = os.WriteFile(args[i+1], []byte("dump"), 0o600)
					}
				}
				return nil, nil
			}
			return []byte("corrupt"), errors.New("exit 1")
		},
	}
	if _, err := cfg.Backup(context.Background()); err == nil || !strings.Contains(err.Error(), "校验") {
		t.Fatalf("校验失败必须报错，得到 %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "center-20261209-120000.dump")); !os.IsNotExist(err) {
		t.Fatalf("校验失败的备份必须删除，stat err = %v", err)
	}
}

func TestPgDumpArgsRejectsBadDSN(t *testing.T) {
	cases := []string{
		"sqlite:///tmp/x.db",
		"postgres://igh@db.local:5432/",
		"://bad",
	}
	for _, dsn := range cases {
		if _, _, err := pgDumpArgs(dsn, "out.dump"); err == nil {
			t.Errorf("%q 应被拒绝", dsn)
		}
	}
}
