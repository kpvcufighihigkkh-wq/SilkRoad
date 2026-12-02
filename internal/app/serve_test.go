package app

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

// fakeServer 记录 Shutdown 的调用次数与收到的 deadline，行为由测试注入。
// 用接口注入而不是起真实 http.Server：本包要守住的是「Shutdown 何时被调用、
// 收到什么 ctx、不返回时如何兜底」，这些都无法从真实监听端口上观察。
type fakeServer struct {
	start    func() error
	shutdown func(context.Context) error

	mu          sync.Mutex
	calls       int
	deadline    time.Time
	hasDeadline bool
}

func (f *fakeServer) Start() error { return f.start() }

func (f *fakeServer) Shutdown(ctx context.Context) error {
	f.mu.Lock()
	f.calls++
	f.deadline, f.hasDeadline = ctx.Deadline()
	f.mu.Unlock()
	return f.shutdown(ctx)
}

func (f *fakeServer) stats() (calls int, deadline time.Time, hasDeadline bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.deadline, f.hasDeadline
}

// ctx 取消必须触发恰好一次 Shutdown；Shutdown 的 ctx 必须带约 timeout 的
// deadline（而不是父 ctx 的取消时刻，否则优雅期等于零）；Serve 返回 nil。
func TestServe_CancelTriggersSingleShutdownWithDeadline(t *testing.T) {
	released := make(chan struct{})
	f := &fakeServer{
		start: func() error {
			<-released
			return http.ErrServerClosed
		},
		shutdown: func(context.Context) error {
			close(released)
			return nil
		},
	}

	timeout := 500 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- Serve(ctx, f, timeout) }()

	cancel()

	// 等待上限取 timeout+2s 而不是固定 2s：本用例只验证"会返回"，
	// 不是测延迟；高负载下固定预算会把调度抖动误判成挂死。
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve = %v, want nil（ctx 取消是正常停机）", err)
		}
	case <-time.After(timeout + 2*time.Second):
		t.Fatalf("Serve 未在 %s 内返回", timeout+2*time.Second)
	}

	calls, deadline, ok := f.stats()
	if calls != 1 {
		t.Errorf("Shutdown 调用次数 = %d, want 1", calls)
	}
	if !ok {
		t.Fatal("Shutdown 收到的 ctx 没有 deadline")
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		t.Errorf("Shutdown deadline 已过期（剩余 %s），优雅期被父 ctx 吞掉了", remaining)
	}
	if remaining > timeout {
		t.Errorf("Shutdown deadline 剩余 %s, want <= %s", remaining, timeout)
	}
}

// Start 返回非 ErrServerClosed 的错误（如端口占用）必须原样立即返回，
// 且不应再调用 Shutdown —— 服务从未成功运行，没有需要优雅关闭的东西。
func TestServe_ReturnsStartErrorImmediately(t *testing.T) {
	want := errors.New("listen tcp :8201: bind: address already in use")
	f := &fakeServer{
		start: func() error { return want },
		shutdown: func(context.Context) error {
			t.Error("Start 失败时不应调用 Shutdown")
			return nil
		},
	}

	err := Serve(context.Background(), f, time.Second)
	if !errors.Is(err, want) {
		t.Fatalf("Serve = %v, want %v", err, want)
	}
	if calls, _, _ := f.stats(); calls != 0 {
		t.Errorf("Shutdown 调用次数 = %d, want 0", calls)
	}
}

// ListenAndServe 在 Shutdown 之后返回 http.ErrServerClosed，
// 这是「已按要求停止」的正常路径，绝不能当作启动失败上报。
func TestServe_StartErrServerClosedIsNormal(t *testing.T) {
	f := &fakeServer{
		start: func() error { return http.ErrServerClosed },
		shutdown: func(context.Context) error {
			t.Error("Start 返回 ErrServerClosed 时不应调用 Shutdown")
			return nil
		},
	}

	if err := Serve(context.Background(), f, time.Second); err != nil {
		t.Fatalf("Serve = %v, want nil（ErrServerClosed 是正常结束）", err)
	}
}

// Shutdown 自身的错误必须原样交给调用方：可能是监听器已在多处被关闭、
// 或优雅期超时，调用方需要根据它决定退出码/日志。
func TestServe_PropagatesShutdownError(t *testing.T) {
	released := make(chan struct{})
	want := errors.New("shutdown failed")
	f := &fakeServer{
		start: func() error {
			<-released
			return http.ErrServerClosed
		},
		shutdown: func(context.Context) error {
			close(released)
			return want
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- Serve(ctx, f, time.Second) }()
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, want) {
			t.Fatalf("Serve = %v, want %v", err, want)
		}
	case <-time.After(time.Second + 2*time.Second):
		t.Fatalf("Serve 未在 %s 内返回", time.Second+2*time.Second)
	}
}

// Shutdown 的实现不理会自己的 ctx 时，Serve 必须用 timeout+ε 兜底返回
// DeadlineExceeded：Windows SCM 的停止时限不接受无限等待，进程至少要在
// 可控时间内交回控制权（真正的强退由下一批的 SCM 集成处理）。
func TestServe_ShutdownIgnoringContextStillReturnsDeadlineExceeded(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	f := &fakeServer{
		start: func() error {
			<-block
			return http.ErrServerClosed
		},
		shutdown: func(context.Context) error {
			<-block
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	timeout := 50 * time.Millisecond
	start := time.Now()
	errCh := make(chan error, 1)
	go func() { errCh <- Serve(ctx, f, timeout) }()
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Serve = %v, want context.DeadlineExceeded", err)
		}
		elapsed := time.Since(start)
		if elapsed < timeout {
			t.Errorf("Serve 仅用 %s 返回，说明没有等优雅期（timeout=%s）", elapsed, timeout)
		}
		if elapsed > timeout+shutdownSlack+500*time.Millisecond {
			t.Errorf("Serve 用了 %s，超出 timeout+ε 兜底窗口", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve 未兜底返回，进程会卡死")
	}
}
