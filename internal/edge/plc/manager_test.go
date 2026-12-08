package plc

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProtocol 返回由 test 控制的字节区，并可模拟断线。
type fakeProtocol struct {
	mu        sync.Mutex
	data      map[int][]byte
	connected bool
	failReads atomic.Bool
	connects  atomic.Int64
}

func newFakeProtocol() *fakeProtocol {
	return &fakeProtocol{data: map[int][]byte{}}
}

func (f *fakeProtocol) Connect() error {
	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	f.connects.Add(1)
	return nil
}

func (f *fakeProtocol) Disconnect() {
	f.mu.Lock()
	f.connected = false
	f.mu.Unlock()
}

func (f *fakeProtocol) IsConnected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeProtocol) ReadArea(db, start, size int) ([]byte, error) {
	if f.failReads.Load() {
		return nil, errFakeRead
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]byte, size)
	if b := f.data[db]; len(b) >= start+size {
		copy(out, b[start:start+size])
	}
	return out, nil
}

func (f *fakeProtocol) WriteArea(db, start int, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	need := start + len(data)
	if need > len(f.data[db]) {
		grown := make([]byte, need)
		copy(grown, f.data[db])
		f.data[db] = grown
	}
	copy(f.data[db][start:], data)
	return nil
}

func (f *fakeProtocol) set(db int, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[db] = append([]byte(nil), data...)
}

var errFakeRead = &fakeErr{"fake read failure"}

type fakeErr struct{ msg string }

func (e *fakeErr) Error() string { return e.msg }

func waitEvent(t *testing.T, ch <-chan Event, pred func(Event) bool) Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if pred(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("等待 PLC 事件超时")
		}
	}
}

func TestManager_EmitsChangedValues(t *testing.T) {
	fake := newFakeProtocol()
	fake.set(1, []byte{0x01, 0x00, 0x00, 0x2A}) // Alarm bit0=1, Count=42

	events := make(chan Event, 16)
	m, err := NewManager([]DeviceConfig{{
		Code: "d1", Host: "x", Port: 102, Protocol: "simulation",
		PollGroups: []PollGroup{{
			Name: "status", IntervalMs: 20, DB: 1, Start: 0, Length: 4,
			Points: []Point{
				{Name: "Alarm", Offset: 0, Type: "bool", Bit: 0},
				{Name: "Count", Offset: 2, Type: "uint16"},
			},
		}},
	}}, Options{
		NewProtocol: func(DeviceConfig) (Protocol, error) { return fake, nil },
		OnEvent:     func(ev Event) { events <- ev },
		MinBackoff:  10 * time.Millisecond,
		MaxBackoff:  20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)

	ev := waitEvent(t, events, func(e Event) bool { return e.Changed["status/Count"] == uint16(42) })
	if ev.Values["status/Alarm"] != true {
		t.Fatalf("快照应包含全部字段，got %+v", ev.Values)
	}

	// 改一个字段：只上报变化部分
	fake.set(1, []byte{0x01, 0x00, 0x00, 0x63})
	ev = waitEvent(t, events, func(e Event) bool { return e.Changed["status/Count"] != nil })
	if ev.Changed["status/Count"] != uint16(99) {
		t.Fatalf("changed Count = %v", ev.Changed["status/Count"])
	}
	if _, ok := ev.Changed["status/Alarm"]; ok {
		t.Fatalf("未变化的字段不应出现在 changed 中: %+v", ev.Changed)
	}

	m.Stop()
	if got := m.Values("d1")["status/Count"]; got != uint16(99) {
		t.Fatalf("Values() = %v", got)
	}
}

// 读失败必须触发重连，而不是原地无限重试。
func TestManager_ReconnectsAfterReadFailure(t *testing.T) {
	fake := newFakeProtocol()
	fake.set(1, []byte{0x00, 0x01})

	connects := make(chan string, 8)
	events := make(chan Event, 8)
	m, err := NewManager([]DeviceConfig{{
		Code: "d1", Host: "x", Port: 102, Protocol: "simulation",
		PollGroups: []PollGroup{{
			Name: "g", IntervalMs: 10, DB: 1, Start: 0, Length: 2,
			Points: []Point{{Name: "V", Offset: 0, Type: "uint16"}},
		}},
	}}, Options{
		NewProtocol: func(DeviceConfig) (Protocol, error) { return fake, nil },
		OnEvent:     func(ev Event) { events <- ev },
		OnConnect: func(_ string, err error) {
			if err == nil {
				// 非阻塞：连接回调由采集 goroutine 同步调用，
				// 测试不消费时不能把采集链路堵死。
				select {
				case connects <- "ok":
				default:
				}
			}
		},
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)

	waitEvent(t, events, func(Event) bool { return true })
	if fake.connects.Load() != 1 {
		t.Fatalf("首次连接次数 = %d", fake.connects.Load())
	}

	fake.failReads.Store(true)
	// 等待至少发生一次重连：读失败 → 断开 → 重连成功
	deadline := time.After(3 * time.Second)
	for fake.connects.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("读失败后未重连，connects=%d", fake.connects.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}

	// 恢复读能力后应继续产出事件
	fake.failReads.Store(false)
	fake.set(1, []byte{0x00, 0x02})
	waitEvent(t, events, func(e Event) bool { return e.Changed["g/V"] == uint16(2) })

	status := m.Status()
	if len(status) != 1 || !status[0].Connected || status[0].Reconnects < 2 {
		t.Fatalf("status = %+v", status)
	}
	m.Stop()
}

func TestManager_ConnectFailureBacksOff(t *testing.T) {
	var attempts atomic.Int64
	m, err := NewManager([]DeviceConfig{{
		Code: "d1", Host: "x", Port: 102,
		ReadBlocks: []ReadBlock{{DB: 1, Start: 0, Size: 2, Tag: "raw"}},
	}}, Options{
		NewProtocol: func(DeviceConfig) (Protocol, error) {
			attempts.Add(1)
			return nil, errFakeRead
		},
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.Start(ctx)
	time.Sleep(120 * time.Millisecond)
	cancel()
	m.Stop()

	n := attempts.Load()
	if n < 2 {
		t.Fatalf("连接失败应持续退避重试，attempts=%d", n)
	}
	// 退避必须真的生效：20ms 上限下，120ms 内尝试次数应远小于"每毫秒一次"
	if n > 40 {
		t.Fatalf("退避未生效，attempts=%d", n)
	}
}
