package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/yourusername/igh-silkroad/internal/config"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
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
