// Package backup 提供中心端 PostgreSQL 与边端 SQLite 的一致性备份（NFR-044）。
//
// 设计取舍：
//   - 中心端用 pg_dump 自定义格式：恢复时可用 pg_restore 选择性还原，
//     且自带校验（--list 能完整读出目录结构才算成功）。
//   - 边端用 VACUUM INTO：直接复制正在写入的 SQLite 文件可能得到撕裂快照，
//     VACUUM INTO 在单个事务内生成一致副本。
//   - 保留期按文件名中的时间戳判断，只清理本程序生成的命名；运维手工放进
//     目录的其它文件永远不会被删除。
package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Kind 区分中心端与边端：两者的备份方式、文件名与扩展名都不同。
type Kind string

const (
	KindCenter Kind = "center"
	KindEdge   Kind = "edge"
)

// stampLayout 是备份文件名中的时间戳（UTC，避免夏令时造成重名/排序错乱）。
const stampLayout = "20060102-150405"

// Runner 执行外部命令，返回合并输出。测试注入它以模拟 pg_dump 失败。
type Runner func(ctx context.Context, name string, args []string, extraEnv []string) ([]byte, error)

// Config 描述一次备份。
type Config struct {
	Kind Kind
	// Source：中心端是 PostgreSQL DSN，边端是 SQLite 文件路径。
	Source string
	// Dir 是备份目录；不存在时自动创建。
	Dir string
	// KeepDays 是保留天数；<= 0 表示不清理旧备份。
	KeepDays int
	// Now 可注入时钟（测试与命名）。
	Now func() time.Time
	// PgDump / PgRestore 是可执行文件名或绝对路径。
	PgDump    string
	PgRestore string
	// Run 可注入命令执行器；nil 表示用 exec.CommandContext。
	Run Runner
}

// Result 是一次备份的结果。
type Result struct {
	Path    string
	Bytes   int64
	Removed []string
}

// Backup 执行备份并清理过期文件。
func (c *Config) Backup(ctx context.Context) (*Result, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(c.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("创建备份目录失败: %w", err)
	}

	now := c.now().UTC()
	var (
		path string
		err  error
	)
	switch c.Kind {
	case KindCenter:
		path = filepath.Join(c.Dir, fmt.Sprintf("center-%s.dump", now.Format(stampLayout)))
		err = c.backupPostgres(ctx, path)
	case KindEdge:
		path = filepath.Join(c.Dir, fmt.Sprintf("edge-%s.db", now.Format(stampLayout)))
		err = c.backupSQLite(ctx, path)
	}
	if err != nil {
		return nil, err
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("备份文件未生成: %w", err)
	}
	if info.Size() == 0 {
		_ = os.Remove(path)
		return nil, errors.New("备份文件为空，已删除")
	}

	removed, err := PruneBackups(c.Dir, c.Kind, now, c.KeepDays)
	if err != nil {
		// 清理失败不影响本次备份的有效性，但要明确告知运维磁盘占用会增长。
		return &Result{Path: path, Bytes: info.Size()}, fmt.Errorf("备份成功，但清理旧备份失败: %w", err)
	}
	return &Result{Path: path, Bytes: info.Size(), Removed: removed}, nil
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.Dir) == "" {
		return errors.New("备份目录不能为空")
	}
	if strings.TrimSpace(c.Source) == "" {
		return errors.New("数据源不能为空（中心端 DATABASE_URL / 边端 DATABASE_PATH）")
	}
	switch c.Kind {
	case KindCenter, KindEdge:
		return nil
	default:
		return fmt.Errorf("未知备份角色 %q（center|edge）", c.Kind)
	}
}

func (c *Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Config) runner() Runner {
	if c.Run != nil {
		return c.Run
	}
	return func(ctx context.Context, name string, args []string, extraEnv []string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = append(os.Environ(), extraEnv...)
		return cmd.CombinedOutput()
	}
}

// backupPostgres 用 pg_dump 生成自定义格式备份，并用 pg_restore --list 校验。
//
// 校验失败会删除残缺文件：保留一个「看起来备份成功、恢复时才发现损坏」的
// dump 比没有备份更危险。
func (c *Config) backupPostgres(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("备份文件已存在（同一秒内重复执行？）: %s", path)
	}
	args, env, err := pgDumpArgs(c.Source, path)
	if err != nil {
		return err
	}

	pgDump := c.PgDump
	if pgDump == "" {
		pgDump = "pg_dump"
	}
	out, err := c.runner()(ctx, pgDump, args, env)
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("pg_dump 失败: %w: %s", err, tail(out))
	}

	pgRestore := c.PgRestore
	if pgRestore == "" {
		pgRestore = "pg_restore"
	}
	if out, err := c.runner()(ctx, pgRestore, []string{"--list", path}, env); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("备份校验失败（pg_restore --list）: %w: %s", err, tail(out))
	}
	return nil
}

// pgDumpArgs 从 URL 形式的 DSN 拆出连接参数。
//
// 不把 DSN 原样放进 argv：那样口令会出现在进程列表与 shell 历史里。
// 口令通过 PGPASSWORD 环境变量传递，sslmode 通过 PGSSLMODE 保持。
func pgDumpArgs(dsn, path string) ([]string, []string, error) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil {
		return nil, nil, fmt.Errorf("DATABASE_URL 不是合法 URL: %w", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return nil, nil, fmt.Errorf("DATABASE_URL 协议必须是 postgres:// 或 postgresql://，当前为 %q", u.Scheme)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if dbName == "" {
		return nil, nil, errors.New("DATABASE_URL 缺少数据库名")
	}

	args := []string{"--format=custom", "--no-owner", "--no-privileges", "--file", path}
	if host := u.Hostname(); host != "" {
		args = append(args, "-h", host)
	}
	if port := u.Port(); port != "" {
		args = append(args, "-p", port)
	}
	var env []string
	if u.User != nil && u.User.Username() != "" {
		args = append(args, "-U", u.User.Username())
		if pass, ok := u.User.Password(); ok {
			env = append(env, "PGPASSWORD="+pass)
		}
	}
	if sslmode := u.Query().Get("sslmode"); sslmode != "" {
		env = append(env, "PGSSLMODE="+sslmode)
	}
	args = append(args, "-d", dbName)
	return args, env, nil
}

// backupSQLite 用 VACUUM INTO 生成一致副本并做 integrity_check。
func (c *Config) backupSQLite(ctx context.Context, path string) error {
	if _, err := os.Stat(c.Source); err != nil {
		return fmt.Errorf("SQLite 数据库不可访问: %w", err)
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("备份文件已存在（同一秒内重复执行？）: %s", path)
	}

	db, err := sql.Open("sqlite", c.Source)
	if err != nil {
		return fmt.Errorf("打开 SQLite 失败: %w", err)
	}
	defer db.Close()

	// VACUUM INTO 的目标必须是字面量路径；按 SQLite 规则转义单引号。
	target := strings.ReplaceAll(path, "'", "''")
	if _, err := db.ExecContext(ctx, "VACUUM INTO '"+target+"'"); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("VACUUM INTO 失败: %w", err)
	}

	verify, err := sql.Open("sqlite", path)
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("打开备份副本失败: %w", err)
	}
	defer verify.Close()

	var result string
	if err := verify.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("备份副本完整性检查失败: %w", err)
	}
	if result != "ok" {
		_ = os.Remove(path)
		return fmt.Errorf("备份副本完整性检查未通过: %s", result)
	}
	return nil
}

// PruneBackups 删除超过 keepDays 的备份。
//
// 只处理「<kind>-YYYYMMDD-HHMMSS.<ext>」这一种命名：目录里运维手工放的
// 文件、其它角色的备份都不会被误删。
func PruneBackups(dir string, kind Kind, now time.Time, keepDays int) ([]string, error) {
	if keepDays <= 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	cutoff := now.UTC().AddDate(0, 0, -keepDays)

	var removed []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		stamp, ok := parseBackupName(kind, entry.Name())
		if !ok || !stamp.Before(cutoff) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := os.Remove(path); err != nil {
			return removed, fmt.Errorf("删除过期备份 %s 失败: %w", entry.Name(), err)
		}
		removed = append(removed, path)
	}
	return removed, nil
}

// parseBackupName 解析备份文件名中的 UTC 时间戳。
func parseBackupName(kind Kind, name string) (time.Time, bool) {
	prefix := string(kind) + "-"
	ext := ".dump"
	if kind == KindEdge {
		ext = ".db"
	}
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ext) {
		return time.Time{}, false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ext)
	stamp, err := time.ParseInLocation(stampLayout, raw, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return stamp, true
}

// tail 截取命令输出的末尾，避免把整段 pg_dump 输出塞进错误信息。
func tail(out []byte) string {
	s := strings.TrimSpace(string(out))
	if len(s) > 400 {
		return s[len(s)-400:]
	}
	return s
}
