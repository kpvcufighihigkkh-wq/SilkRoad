package plc

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueue_DropsWhenFull(t *testing.T) {
	q := NewQueue(2)
	if !q.Push(Event{Device: "a"}) || !q.Push(Event{Device: "b"}) {
		t.Fatal("前两条应入队")
	}
	if q.Push(Event{Device: "c"}) {
		t.Fatal("队列满时应丢弃")
	}
	if q.Dropped() != 1 {
		t.Fatalf("dropped = %d, want 1", q.Dropped())
	}
	if q.Len() != 2 || q.Cap() != 2 {
		t.Fatalf("len/cap = %d/%d", q.Len(), q.Cap())
	}
}

func TestQueue_RunConsumesUntilCancel(t *testing.T) {
	q := NewQueue(4)
	var got atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		q.Run(ctx, func(Event) error { got.Add(1); return nil })
		close(done)
	}()

	for i := 0; i < 3; i++ {
		q.Push(Event{Device: "d"})
	}
	deadline := time.After(2 * time.Second)
	for got.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("只消费了 %d 条", got.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run 未在 ctx 取消后退出")
	}
}

func TestQueue_ClosedPushFails(t *testing.T) {
	q := NewQueue(2)
	q.Close()
	if q.Push(Event{}) {
		t.Fatal("关闭后 Push 应失败")
	}
}
