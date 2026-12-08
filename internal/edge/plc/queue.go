package plc

import (
	"context"
	"sync"
	"sync/atomic"
)

// Queue 是 PLC 读取与业务消费之间的内存缓冲（EDGE-006）。
//
// 语义是"丢了比堵住好"：队列满时新事件直接丢弃并计数，而不是阻塞采集
// goroutine。PLC 采集一旦被业务处理拖慢，读周期就会漂移，进而漏掉
// 短脉冲；丢一条事件至少可由 Dropped 计数暴露出来。
type Queue struct {
	ch      chan Event
	dropped atomic.Uint64
	closed  atomic.Bool

	mu sync.Mutex
}

// NewQueue 创建容量为 capacity 的队列；capacity < 1 时取 256。
func NewQueue(capacity int) *Queue {
	if capacity < 1 {
		capacity = 256
	}
	return &Queue{ch: make(chan Event, capacity)}
}

// Push 非阻塞入队。队列已满返回 false 并累加丢弃计数。
func (q *Queue) Push(ev Event) bool {
	if q.closed.Load() {
		return false
	}
	select {
	case q.ch <- ev:
		return true
	default:
		q.dropped.Add(1)
		return false
	}
}

// Run 阻塞消费直到 ctx 取消。
//
// handler 返回错误不会中断消费：单条业务失败不应该让整条采集链路停摆，
// 错误由 handler 自己记录。
func (q *Queue) Run(ctx context.Context, handler func(Event) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-q.ch:
			if handler != nil {
				_ = handler(ev)
			}
		}
	}
}

// Close 标记关闭并关闭通道。必须在保证没有并发 Push 的前提下调用。
func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed.Swap(true) {
		return
	}
	close(q.ch)
}

// Dropped 返回因队列满被丢弃的事件数。
func (q *Queue) Dropped() uint64 { return q.dropped.Load() }

// Len 返回当前排队长度。
func (q *Queue) Len() int { return len(q.ch) }

// Cap 返回队列容量。
func (q *Queue) Cap() int { return cap(q.ch) }
