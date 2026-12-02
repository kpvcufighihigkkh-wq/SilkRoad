package edge_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/sync/edge"
)

// 未 Start 就 Stop 必须立即返回。
//
// 修复前 Stop 直接 <-s.done，而 done 只在调度 goroutine 退出时关闭 ——
// 从未 Start 就永远没人关它，Windows 服务的停止流程会卡死在 SCM 的
// StopPending 里，直到超时被杀。SCM 集成之前必须先用普通进程守住这一点。
func TestScheduler_StopBeforeStartReturnsPromptly(t *testing.T) {
	client := setupEdgeClient(t)
	s := edge.NewScheduler(
		edge.NewUploader(client, "edge-001", "http://127.0.0.1:1", "test-token"),
		time.Hour,
	)

	returned := make(chan struct{})
	go func() {
		s.Stop()
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("未 Start 时 Stop 在 100ms 内未返回（会卡死服务停止流程）")
	}
}

// 上传在飞时 Stop：Stop 必须先取消派生 ctx 让在途 HTTP 请求中止，
// 再等待调度 goroutine 退出。
//
// 修复前 Stop 只 close(s.stop) 再等 done：调度 goroutine 此刻阻塞在
// Upload 的 http.Do 上，而 stop channel 要等本轮 Upload 返回才会被 select
// 看到 —— 中心永不回包时 Stop 永久阻塞。
//
// 记录语义：请求结果未知（被中止），必须保持 pending 且不得被标成 failed；
// 之后连上正常中心重新 Upload 仍能成功送达 —— 停机不能造成静默丢数。
func TestScheduler_StopAbortsInFlightUploadAndKeepsRecordPending(t *testing.T) {
	client := setupEdgeClient(t)
	ctx := context.Background()

	row, err := client.Lot.Create().
		SetLotNumber("LOT-SCHED-STOP").
		SetProductType("FDY").
		SetPlannedQuantity(100).
		Save(ctx)
	if err != nil {
		t.Fatalf("创建待同步批次失败: %v", err)
	}

	// 永不回包的 Center：handler 一直等到测试显式放行才返回。
	// 用独立的 release 而不是只等请求 ctx：请求被客户端取消后，
	// 服务端连接的关闭时机由底层传输决定，不能拿它来卡测试清理。
	arrived := make(chan struct{})
	release := make(chan struct{})
	var (
		arrivedOnce sync.Once
		releaseOnce sync.Once
	)
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	blocking := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrivedOnce.Do(func() { close(arrived) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(blocking.Close)
	// t.Cleanup 后注册先执行：放行 handler 先于关闭 httptest.Server，
	// 否则 Close 会等这个永不回包的请求直到超时。
	t.Cleanup(unblock)

	s := edge.NewScheduler(
		edge.NewUploader(client, "edge-001", blocking.URL, "test-token"),
		5*time.Millisecond,
	)
	s.Start(ctx)

	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("上传请求未在 5s 内到达 Center 桩")
	}

	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("上传在飞时 Stop 在 1s 内未返回（未先取消在途请求）")
	}

	// Stop 返回后调度 goroutine 已退出，可安全读库。
	after, err := client.Lot.Get(ctx, row.ID)
	if err != nil {
		t.Fatalf("重新读取批次失败: %v", err)
	}
	if after.SyncStatus == lot.SyncStatusFailed {
		t.Fatalf("SyncStatus = %q, 停机/取消不得把记录标记为 failed", after.SyncStatus)
	}
	if after.SyncStatus != lot.SyncStatusPending {
		t.Fatalf("SyncStatus = %q, want %q（结果未知的记录必须留待重试）",
			after.SyncStatus, lot.SyncStatusPending)
	}

	// 换成正常 Center，同一记录必须能送达并被标记 synced。
	good, _ := newCenterStub(t, http.StatusOK, map[string]interface{}{
		"applied":  1,
		"rejected": 0,
	})
	u := edge.NewUploader(client, "edge-001", good.URL, "test-token")
	resp, err := u.Upload(ctx)
	if err != nil {
		t.Fatalf("正常中心 Upload 失败: %v", err)
	}
	if resp.Applied != 1 {
		t.Errorf("Applied = %d, want 1", resp.Applied)
	}

	synced, err := client.Lot.Get(ctx, row.ID)
	if err != nil {
		t.Fatalf("重新读取批次失败: %v", err)
	}
	if synced.SyncStatus != lot.SyncStatusSynced {
		t.Errorf("SyncStatus = %q, want %q", synced.SyncStatus, lot.SyncStatusSynced)
	}
}
