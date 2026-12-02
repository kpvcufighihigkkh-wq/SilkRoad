package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourusername/igh-silkroad/internal/config"
)

// 假驱动名。仅用于验证 database/sql 的池参数确实被应用，
// 不参与任何业务断言（业务数据一律走真实库）。
const fakeDriverName = "igh-center-test-fake"

func init() {
	sql.Register(fakeDriverName, fakeDriver{})
}

// fakeDriver 提供「永远连接成功」的空连接，用于观察连接池行为。
type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return &fakeConn{}, nil }

type fakeConn struct{}

func (*fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("fake: prepare not supported")
}
func (*fakeConn) Close() error { return nil }
func (*fakeConn) Begin() (driver.Tx, error) {
	return nil, errors.New("fake: begin not supported")
}
func (*fakeConn) Ping(context.Context) error { return nil }

// 不可达 DSN：本机回环的 1 号端口必然拒绝连接，可立即失败，
// 与真实「库没起来」的报错路径一致（dial 层错误）。
const unreachableDSN = "postgres://igh:igh_dev_password@127.0.0.1:1/igh?sslmode=disable&connect_timeout=1"

// 连接池常量与代码实际池参数必须同源。
//
// database/sql 的 Stats 只暴露 MaxOpenConnections；MaxIdleConns 与
// ConnMaxLifetime 无法直接读出，因此这里同时断言「常量 == centerPoolConfig()」
// 这一唯一来源，再用行为测试证明 openPool 确实把它们交给了 database/sql。
func TestPoolConfigMatchesConstants(t *testing.T) {
	cfg := centerPoolConfig()

	if cfg.MaxOpenConns != dbMaxOpenConns {
		t.Fatalf("MaxOpenConns = %d, want %d", cfg.MaxOpenConns, dbMaxOpenConns)
	}
	if cfg.MaxIdleConns != dbMaxIdleConns {
		t.Fatalf("MaxIdleConns = %d, want %d", cfg.MaxIdleConns, dbMaxIdleConns)
	}
	if cfg.ConnMaxLifetime != dbConnMaxLifetime {
		t.Fatalf("ConnMaxLifetime = %s, want %s", cfg.ConnMaxLifetime, dbConnMaxLifetime)
	}
	if cfg.MaxIdleConns > cfg.MaxOpenConns {
		t.Fatalf("MaxIdleConns(%d) 不能大于 MaxOpenConns(%d)", cfg.MaxIdleConns, cfg.MaxOpenConns)
	}
	if cfg.ConnMaxLifetime <= 0 {
		t.Fatalf("ConnMaxLifetime 必须为正，得到 %s", cfg.ConnMaxLifetime)
	}
}

// 成功连接后，Stats().MaxOpenConnections 必须等于设定的池上限；
// 同时用行为验证 MaxIdleConns 生效：占满上限再全部归还，只保留 idle 个空闲连接。
func TestOpenPoolAppliesConfig(t *testing.T) {
	cfg := centerPoolConfig()

	db, err := openPool(fakeDriverName, "fake-dsn", cfg)
	if err != nil {
		t.Fatalf("openPool: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("PingContext: %v", err)
	}
	if got := db.Stats().MaxOpenConnections; got != dbMaxOpenConns {
		t.Fatalf("Stats().MaxOpenConnections = %d, want %d", got, dbMaxOpenConns)
	}

	// 并发占满 MaxOpenConns 个连接，全部归还后检查空闲上限。
	var wg sync.WaitGroup
	release := make(chan struct{})
	acquired := make(chan struct{}, dbMaxOpenConns)
	conns := make([]*sql.Conn, dbMaxOpenConns)
	errs := make([]error, dbMaxOpenConns)
	for i := 0; i < dbMaxOpenConns; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conns[i], errs[i] = db.Conn(ctx)
			acquired <- struct{}{}
			<-release
		}(i)
	}
	for i := 0; i < dbMaxOpenConns; i++ {
		<-acquired
	}
	close(release)
	wg.Wait()

	for i, conn := range conns {
		if errs[i] != nil {
			t.Fatalf("第 %d 个连接获取失败: %v", i, errs[i])
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("第 %d 个连接关闭失败: %v", i, err)
		}
	}

	stats := db.Stats()
	if stats.Idle != dbMaxIdleConns {
		t.Fatalf("归还后空闲连接 = %d, want %d", stats.Idle, dbMaxIdleConns)
	}
	if want := int64(dbMaxOpenConns - dbMaxIdleConns); stats.MaxIdleClosed != want {
		t.Fatalf("MaxIdleClosed = %d, want %d（超出的空闲连接应被关闭）", stats.MaxIdleClosed, want)
	}
}

// ConnMaxLifetime 无法从 Stats 读出，用行为验证 openPool 确实交给了 database/sql：
// 连接存活超过 lifetime 后再次取用，旧连接必须因过期被关闭。
func TestOpenPoolAppliesConnMaxLifetime(t *testing.T) {
	cfg := poolConfig{
		MaxOpenConns:    1,
		MaxIdleConns:    1,
		ConnMaxLifetime: 20 * time.Millisecond,
	}
	db, err := openPool(fakeDriverName, "fake-dsn", cfg)
	if err != nil {
		t.Fatalf("openPool: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	first, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("首次取连接: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("首次归还: %v", err)
	}

	// 等待超过 lifetime，旧连接在下次取用时必须被回收。
	time.Sleep(3 * cfg.ConnMaxLifetime)

	second, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("再次取连接: %v", err)
	}
	defer second.Close()

	if got := db.Stats().MaxLifetimeClosed; got != 1 {
		t.Fatalf("MaxLifetimeClosed = %d, want 1（过期连接未被回收，说明 ConnMaxLifetime 未生效）", got)
	}
}

// 重试语义：8 次重试，共 9 次尝试；退避间隔按 2 倍增长；最终返回最后一次错误。
// 用假 try 精确观察尝试次数，避免依赖真实网络。
func TestConnectWithRetryExhaustsAttempts(t *testing.T) {
	if maxConnectRetries != 8 {
		t.Fatalf("maxConnectRetries = %d, want 8（SRS NFR-082：最多重试 8 次）", maxConnectRetries)
	}

	const base = 10 * time.Millisecond
	var sleeps []time.Duration
	attempts := 0
	sentinel := errors.New("boom")

	err := connectWithRetry(context.Background(), base, func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}, func() error {
		attempts++
		return fmt.Errorf("attempt %d: %w", attempts, sentinel)
	})

	if err == nil {
		t.Fatal("全部尝试失败时必须返回错误")
	}
	if attempts != maxConnectRetries+1 {
		t.Fatalf("尝试次数 = %d, want %d（8 次重试，共 9 次尝试）", attempts, maxConnectRetries+1)
	}
	if len(sleeps) != maxConnectRetries {
		t.Fatalf("退避次数 = %d, want %d", len(sleeps), maxConnectRetries)
	}
	for i, d := range sleeps {
		if want := base << i; d != want {
			t.Fatalf("第 %d 次退避 = %s, want %s（应逐次翻倍）", i+1, d, want)
		}
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("错误应包裹最后一次尝试的错误，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "attempt 9") {
		t.Fatalf("错误应来自最后一次尝试，得到 %v", err)
	}
}

// 中途成功即停止重试，且不再额外退避。
func TestConnectWithRetryStopsOnSuccess(t *testing.T) {
	var sleeps []time.Duration
	calls := 0

	err := connectWithRetry(context.Background(), 5*time.Millisecond, func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}, func() error {
		calls++
		if calls < 3 {
			return errors.New("not yet")
		}
		return nil
	})

	if err != nil {
		t.Fatalf("第 3 次尝试成功后应返回 nil，得到 %v", err)
	}
	if calls != 3 {
		t.Fatalf("调用次数 = %d, want 3", calls)
	}
	want := []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	if len(sleeps) != len(want) {
		t.Fatalf("退避次数 = %d, want %d", len(sleeps), len(want))
	}
	for i := range want {
		if sleeps[i] != want[i] {
			t.Fatalf("第 %d 次退避 = %s, want %s", i+1, sleeps[i], want[i])
		}
	}
}

// 不可达 DSN：真实拨号失败，按常量重试 8 次，最终返回含最后一次拨号错误的失败。
// 注入 1ms base 与假 sleep，测试不真实等待。
func TestOpenCenterDBRetriesUnreachableDSN(t *testing.T) {
	const base = time.Millisecond
	var sleeps []time.Duration

	client, err := openCenterDB(context.Background(), unreachableDSN, base, func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	})

	if err == nil {
		t.Fatal("不可达 DSN 必须返回错误")
	}
	if client != nil {
		t.Fatal("连接失败时不得返回 ent 客户端")
	}
	if len(sleeps) != maxConnectRetries {
		t.Fatalf("退避次数 = %d, want %d", len(sleeps), maxConnectRetries)
	}
	for i, d := range sleeps {
		if want := base << i; d != want {
			t.Fatalf("第 %d 次退避 = %s, want %s（应逐次翻倍）", i+1, d, want)
		}
	}
	if !strings.Contains(err.Error(), "共 9 次尝试") {
		t.Fatalf("错误应说明尝试次数，得到 %v", err)
	}
	// 必须带上最后一次（也是唯一有意义的）拨号错误，而不是笼统的失败说明。
	if !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("错误未包含最后一次拨号错误，得到 %v", err)
	}
}

// AUTO_MIGRATE 开启但连接失败：必须直接返回连接错误，不执行任何 DDL。
// 若迁移先于连接判定执行，client 为 nil，Schema.Create 会 panic —— 能正常返回
// 即证明「连接成功后才迁移」这道闸门有效。
func TestInitDatabaseSkipsMigrationWhenConnectFails(t *testing.T) {
	var sleeps int
	client, err := initDatabase(context.Background(), unreachableDSN, time.Millisecond, func(context.Context, time.Duration) error {
		sleeps++
		return nil
	}, true, "development")

	if err == nil {
		t.Fatal("不可达 DSN 必须返回错误（main 据此以非零码退出）")
	}
	if client != nil {
		t.Fatal("连接失败时不得返回 ent 客户端")
	}
	if !strings.Contains(err.Error(), "Failed connecting to database") {
		t.Fatalf("错误应为连接失败，得到 %v", err)
	}
	if sleeps != maxConnectRetries {
		t.Fatalf("退避次数 = %d, want %d", sleeps, maxConnectRetries)
	}
}

// ctx 已取消时不得再发起连接尝试，必须立即返回 context.Canceled。
// 服务停止（SCM Stop / Ctrl+C）时不能先站完整个 4 分钟退避窗口。
func TestConnectWithRetryCancelledContextReturnsImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	calls := 0
	start := time.Now()
	err := connectWithRetry(ctx, time.Hour, sleepWithContext, func() error {
		calls++
		return errors.New("不应被调用")
	})
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 0 {
		t.Fatalf("ctx 已取消时仍发起了 %d 次尝试", calls)
	}
	if elapsed >= time.Second {
		t.Fatalf("ctx 已取消时耗时 %s，want <1s", elapsed)
	}
}

// 退避等待中途取消也必须立即返回：真实场景里 base 是 1s 起的指数退避，
// 最长一次等待 128s，取消不能等它睡完。
func TestConnectWithRetryCancelDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := connectWithRetry(ctx, time.Hour, sleepWithContext, func() error {
		return errors.New("库还不可达")
	})
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("退避中取消耗时 %s，want <1s", elapsed)
	}
}

// 未取消时 sleepWithContext 必须真的等满时长，否则退避语义被悄悄破坏。
func TestSleepWithContextWaits(t *testing.T) {
	start := time.Now()
	if err := sleepWithContext(context.Background(), 20*time.Millisecond); err != nil {
		t.Fatalf("sleepWithContext = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatalf("仅等待 %s，want >= 20ms", elapsed)
	}
}

// run 的第一件事是装配日志落盘：目录不可用必须启动即失败，
// 且错误点名 CENTER_LOG_FILE（不是边端的 EDGE_LOG_FILE），
// 不能带着一个不可知的日志状态继续连库。
func TestRun_FailsWhenLogFileUnusable(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("写占位文件失败: %v", err)
	}

	cfg := &config.Config{Role: config.RoleCenter, LogFile: blocker}
	err := run(context.Background(), cfg)
	if err == nil {
		t.Fatal("日志目录不可用时 run 必须返回错误")
	}
	if !strings.Contains(err.Error(), "CENTER_LOG_FILE") {
		t.Errorf("错误信息必须点名 CENTER_LOG_FILE，得到 %v", err)
	}
}
