package edge

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

// Scheduler 定时触发上传重试。
// 实时上传由业务操作触发，本调度器是网络故障后的兜底。
type Scheduler struct {
	uploader *Uploader
	interval time.Duration
	done     chan struct{}

	// mu 保护启动状态与派生 cancel。
	//
	// Stop 可能来自与 Start 不同的 goroutine（Windows 服务化后是 SCM 控制
	// 线程），必须能原子地看到「是否已启动」和「该取消哪个 ctx」。
	mu      sync.Mutex
	started bool
	stopped bool
	cancel  context.CancelFunc
}

// NewScheduler 创建调度器
func NewScheduler(uploader *Uploader, interval time.Duration) *Scheduler {
	return &Scheduler{
		uploader: uploader,
		interval: interval,
		done:     make(chan struct{}),
	}
}

// Start 启动调度（非阻塞）。
//
// 派生一个可取消的 ctx 并保存 cancel：在途 Upload 用它发 HTTP 请求，
// Stop 取消它就能立刻中止请求，而不必等本轮上传自然结束（中心失联时
// 可能拖到 http.Client 的 30s 超时）。
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	if s.started || s.stopped {
		// 重复 Start 是空操作；Stop 之后再 Start 也不得复活调度 ——
		// 调用方已经认为它停了，重新启动会让后续 Stop 的等待语义失真。
		s.mu.Unlock()
		return
	}
	s.started = true
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.mu.Unlock()

	go func() {
		defer close(s.done)
		// 调度自然退出（父 ctx 取消）时也要释放派生 ctx，
		// 否则父 ctx 生命周期更长时会遗留一个挂在它上面的子节点。
		defer cancel()

		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()

		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				resp, err := s.uploader.Upload(runCtx)
				if err != nil {
					// 已有实时上传在飞行时跳过本轮是正常的，不是故障：
					// 被跳过的记录仍是 pending，下一轮会重新采集。
					if errors.Is(err, ErrUploadInProgress) {
						log.Println("⏭️  已有上传在进行中，跳过本轮定时同步")
						continue
					}
					if errors.Is(err, context.Canceled) {
						// 本轮上传是被 Stop 主动中止的，不是同步故障，
						// 不必按「失败」刷日志。
						return
					}
					log.Printf("⚠️  定时同步失败: %v", err)
					continue
				}
				if resp.Applied > 0 || resp.Rejected > 0 {
					log.Printf("✅ 定时同步: applied=%d rejected=%d", resp.Applied, resp.Rejected)
				}
			}
		}
	}()
}

// Stop 停止调度并等待退出。可重复调用。
//
// 顺序固定为「先取消，再等待」：先 cancel 让在途 Upload 的 HTTP 请求
// 立即返回，再等调度 goroutine 收尾。反过来（先等 done）在中心不回包时
// 会一直阻塞。未 Start 时没有 goroutine 可等，直接返回。
func (s *Scheduler) Stop() {
	s.mu.Lock()
	s.stopped = true
	started := s.started
	cancel := s.cancel
	s.mu.Unlock()

	// ctx 的 cancel 可重复调用，两次 Stop 并发也安全。
	if cancel != nil {
		cancel()
	}
	if !started {
		return
	}
	<-s.done
}
