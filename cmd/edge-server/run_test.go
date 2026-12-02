package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/yourusername/igh-silkroad/internal/config"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/logging"
	"github.com/yourusername/igh-silkroad/internal/service"
	_ "modernc.org/sqlite"
)

// 本用例验证「普通进程级别的优雅停机」：不注册服务、不碰注册表，
// 只用临时 SQLite + 临时空闲端口证明 run(ctx) 可取消、资源确实释放、
// 初始化可重复执行且不重复建号。SCM 集成需要真装主机，留到下一批。

// freeTCPPort 借内核分配一个空闲端口后立即释放。
// 只用于测试，避开 8080/8081/8101/8201 上可能存在的现有服务。
func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("申请临时端口失败: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// edgeRunTestConfig 构造一份完整的边端配置，不依赖宿主机环境变量。
func edgeRunTestConfig(port int, dbPath string) *config.Config {
	return &config.Config{
		Role:              config.RoleEdge,
		Env:               "development",
		Port:              port,
		JWTSecret:         config.DefaultEdgeJWTSecret,
		DatabasePath:      dbPath,
		EdgeID:            "edge-runtest",
		CenterURL:         "http://127.0.0.1:1", // 1h 间隔下不会触发上传
		CenterToken:       "run-test-center-token",
		SyncInterval:      time.Hour,
		EdgeAdminUsername: "edgeadmin",
		EdgeAdminPassword: "run-test-password",
	}
}

// waitEdgeHealthy 轮询 /health，直到服务真正开始监听。
func waitEdgeHealthy(t *testing.T, port int) {
	t.Helper()
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			t.Logf("/health 返回 %d: %s", resp.StatusCode, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("/health 在 10s 内未就绪（端口 %d）", port)
}

// countUsers 直接读库统计本地账号数。
func countUsers(t *testing.T, dbPath string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer db.Close()

	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	defer client.Close()

	n, err := client.User.Query().Count(context.Background())
	if err != nil {
		t.Fatalf("统计账号失败: %v", err)
	}
	return n
}

// runEdgeAndCancel 启动 run，等 /health 就绪后取消 ctx，
// 断言 run 在 1s 内返回 nil。
func runEdgeAndCancel(t *testing.T, cfg *config.Config) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // 断言提前失败时也别把服务留在后台

	errCh := make(chan error, 1)
	go func() { errCh <- run(ctx, cfg) }()

	waitEdgeHealthy(t, cfg.Port)

	start := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run = %v, want nil（ctx 取消是正常停机）", err)
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("cancel 后 run 用了 %s 才返回，want <1s", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("cancel 后 run 未在 5s 内返回")
	}
}

func TestRun_CancelsGracefullyAndReleasesSQLite(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "edge.db")

	// 首次运行：/health 可用、建出一个初始管理员。
	runEdgeAndCancel(t, edgeRunTestConfig(freeTCPPort(t), dbPath))
	if n := countUsers(t, dbPath); n != 1 {
		t.Fatalf("首次运行后账号数 = %d, want 1", n)
	}

	// run 返回后连接池必须已关闭：Windows 上文件仍被占用时重命名会失败，
	// 这是「进程能干净退出」最直接的证据（任务管理器之外可观测的判据）。
	moved := dbPath + ".moved"
	if err := os.Rename(dbPath, moved); err != nil {
		t.Fatalf("run 返回后 SQLite 文件仍被占用: %v", err)
	}
	if err := os.Rename(moved, dbPath); err != nil {
		t.Fatalf("恢复 SQLite 文件名失败: %v", err)
	}

	// 同一库第二次运行：不得新增管理员（首次建号只发生一次）。
	runEdgeAndCancel(t, edgeRunTestConfig(freeTCPPort(t), dbPath))
	if n := countUsers(t, dbPath); n != 1 {
		t.Fatalf("二次运行后账号数 = %d, want 1（不得重复建号）", n)
	}
}

// 端到端守住 task 1 的接线：run 必须把数据目录传给 bootstrap，
// 自动生成的初始密码落在数据库同目录，而不是只停留在 service 单测里。
func TestRun_WritesGeneratedPasswordFileIntoDataDir(t *testing.T) {
	dir := t.TempDir()
	cfg := edgeRunTestConfig(freeTCPPort(t), filepath.Join(dir, "edge.db"))
	cfg.EdgeAdminPassword = "" // 未提供密码 → 自动生成并落盘

	runEdgeAndCancel(t, cfg)

	path := filepath.Join(dir, service.InitialAdminPasswordFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("初始密码文件未写入数据目录: %v", err)
	}
	if got := strings.TrimSpace(string(data)); len(got) != service.BootstrapPasswordLength {
		t.Fatalf("文件中的密码长度 = %d, want %d", len(got), service.BootstrapPasswordLength)
	}
}

// 日志落盘必须由 run 装配：临时目录里出现当天文件，且包含启动期日志。
// 这守住「初始化放在 run 开头、任何运行期日志之前」这条接线。
func TestRun_WritesDailyLogFile(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}

	cfg := edgeRunTestConfig(freeTCPPort(t), filepath.Join(dir, "edge.db"))
	cfg.LogFile = logDir

	oldOut := log.Writer()
	t.Cleanup(func() { log.SetOutput(oldOut) })
	// run 不再自行关闭文件日志（main 在最终日志后才关）：测试结束时
	// 显式关闭，避免临时目录里的文件句柄泄漏到下一个用例。
	t.Cleanup(logging.Close)

	runEdgeAndCancel(t, cfg)

	path := filepath.Join(logDir, "edge-"+time.Now().Format("2006-01-02")+".log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("当天日志文件未生成: %v", err)
	}
	if !strings.Contains(string(data), "Edge server initialized") {
		t.Fatalf("日志文件缺少启动期日志:\n%s", data)
	}
}

// 日志目录不可用必须按启动失败处理，且在打开数据库之前退出：
// 服务跑起来却没有日志，比启动失败更难排查。
func TestRun_FailsWhenLogFileUnusable(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("写占位文件失败: %v", err)
	}

	dbPath := filepath.Join(dir, "edge.db")
	cfg := edgeRunTestConfig(freeTCPPort(t), dbPath)
	cfg.LogFile = blocker
	// 前一个用例可能留下了文件 writer；先收尾再断言初始化失败。
	t.Cleanup(logging.Close)

	err := run(context.Background(), cfg)
	if err == nil {
		t.Fatal("日志目录不可用时 run 必须返回错误")
	}
	if !strings.Contains(err.Error(), "EDGE_LOG_FILE") {
		t.Errorf("错误信息必须点名 EDGE_LOG_FILE，得到 %v", err)
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Errorf("日志初始化失败后不应继续打开数据库（Stat err = %v）", statErr)
	}
}

// 边端常以 Windows 服务运行，日志会被采集器转发并长期留存；密码一旦进日志，
// 落盘带来的「只此一份」就形同虚设。用仓库内已有的 log.SetOutput 捕获手法
// 对真实 run 路径做断言，而不是只测 service 层。
func TestRun_GeneratedPasswordNeverAppearsInLog(t *testing.T) {
	dir := t.TempDir()
	cfg := edgeRunTestConfig(freeTCPPort(t), filepath.Join(dir, "edge.db"))
	cfg.EdgeAdminPassword = "" // 触发自动生成 + 落盘

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	runEdgeAndCancel(t, cfg)

	// run 已返回，日志 goroutine 不会再写入，可安全读取。
	logs := buf.String()

	path := filepath.Join(dir, service.InitialAdminPasswordFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("初始密码文件未写入数据目录: %v", err)
	}
	password := strings.TrimSpace(string(data))
	if password == "" {
		t.Fatal("初始密码文件为空")
	}

	if strings.Contains(logs, password) {
		t.Fatalf("日志中出现了自动生成的初始密码 %q:\n%s", password, logs)
	}
	if !strings.Contains(logs, path) {
		t.Fatalf("日志未给出密码文件路径 %q:\n%s", path, logs)
	}
}
