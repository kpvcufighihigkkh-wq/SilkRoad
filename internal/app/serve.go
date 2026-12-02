// Package app 提供中心端与边端进程共用的运行期辅助。
//
// 单独成包的原因：Windows 服务化要求「启动 HTTP 服务 → 收到停止指令 →
// 有界优雅关闭」这条路径同时服务于本地进程（Ctrl+C/SIGTERM）与 SCM 的
// Stop（下一批）。如果每个 main 各写一份 goroutine + Shutdown，两条路径
// 迟早分叉，且无法在不注册服务的前提下测试停机行为。
package app

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"
)

// Server 是 *http.Server 所需的最小行为集合。
//
// 用接口而非具体 *http.Server：server 包把监听器封装在 CenterServer /
// EdgeServer 里，为了拿到底层 http.Server 而提供访问器会破坏封装；
// 接口也让单测能注入「Shutdown 不返回」等病态实现。
type Server interface {
	Start() error
	Shutdown(ctx context.Context) error
}

// shutdownSlack 是 Shutdown 实现不遵守自己 ctx 时的兜底余量。
// 取 100ms：比任何一次正常的关闭收尾都短，又足以吸收调度抖动，
// 使 Serve 的返回时刻稳定落在 timeout+ε 而不是紧贴 timeout。
const shutdownSlack = 100 * time.Millisecond

// Serve 启动 srv 并阻塞到 ctx 取消（或启动失败），然后执行一次有界优雅关闭。
//
// 语义：
//   - Start 在独立 goroutine 中执行，避免占用调用方；
//   - ctx 取消 → 调一次 Shutdown，传入带 timeout 的独立 ctx，返回 Shutdown 的错误；
//   - Start 返回 http.ErrServerClosed → 视为正常结束，返回 nil；
//   - Start 返回其它错误 → 立即原样返回，不调用 Shutdown；
//   - Shutdown 不理会自己的 ctx → timeout+shutdownSlack 后返回
//     context.DeadlineExceeded，不让进程无限等待。
//
// 关停必须用独立 ctx：父 ctx 此时已是 Canceled，直接复用会让 Shutdown
// 立刻放弃，在途请求被硬断 —— 那正是本切片要消除的行为。
func Serve(ctx context.Context, srv Server, timeout time.Duration) error {
	startErr := make(chan error, 1)
	go func() { startErr <- srv.Start() }()

	select {
	case err := <-startErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	log.Println("开始优雅关闭服务器...")

	shutdownErr := make(chan error, 1)
	go func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		shutdownErr <- srv.Shutdown(shutdownCtx)
	}()

	// Shutdown 若连自己的 ctx 都不遵守（实现缺陷或底层挂死），
	// 这里兜底返回，保证 Serve 的耗时上界可预测。
	timer := time.NewTimer(timeout + shutdownSlack)
	defer timer.Stop()

	select {
	case err := <-shutdownErr:
		return err
	case <-timer.C:
		// Shutdown 的 goroutine 可能仍在运行（泄漏），这是有意的取舍：
		// 让调用方拿回控制权比等待一个已违约的实现更安全。
		return context.DeadlineExceeded
	}
}
