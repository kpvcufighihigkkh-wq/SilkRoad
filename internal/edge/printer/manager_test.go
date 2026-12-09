package printer

import (
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// startFakePrinter 起一个只接收一次连接的假打印机，把收到的字节送到通道。
func startFakePrinter(t *testing.T) (int, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	received := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		b, _ := io.ReadAll(conn)
		received <- string(b)
	}()
	return ln.Addr().(*net.TCPAddr).Port, received
}

func testManager(t *testing.T, port int) *Manager {
	t.Helper()
	m, err := NewManager(&File{
		QueueSize: 4,
		Templates: map[string]string{"label": "^XA^FD{{.bobbin_number}}^FS^XZ"},
		Printers: []Printer{{
			Code: "p1", Protocol: "zpl", Host: "127.0.0.1", Port: port,
			TimeoutSec: 2, Retries: 0, Template: "label",
		}},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	t.Cleanup(m.Close)
	return m
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待状态超时")
}

// 打印必须把模板渲染结果原样送到打印机，并计入 printed。
func TestManager_PrintDeliversRenderedPayload(t *testing.T) {
	port, received := startFakePrinter(t)
	m := testManager(t, port)

	if err := m.Print("p1", "", map[string]any{"bobbin_number": "B-001"}); err != nil {
		t.Fatalf("print: %v", err)
	}

	select {
	case got := <-received:
		if got != "^XA^FDB-001^FS^XZ" {
			t.Fatalf("payload = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("打印机未收到标签")
	}

	waitFor(t, func() bool { return m.Status()[0].Printed == 1 })
	st := m.Status()[0]
	if !st.Online || st.LastError != "" {
		t.Fatalf("unexpected status: %+v", st)
	}
}

// 首次发送失败要按配置重试，成功后不能计入 failed。
func TestManager_PrintRetriesAfterDialFailure(t *testing.T) {
	port, received := startFakePrinter(t)
	m := testManager(t, port)

	calls := 0
	realDial := m.dial
	m.dial = func(network, address string, timeout time.Duration) (net.Conn, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("connection refused")
		}
		return realDial(network, address, timeout)
	}
	m.printers["p1"].cfg.Retries = 1
	m.backoff = time.Millisecond

	if err := m.Print("p1", "", map[string]any{"bobbin_number": "B-002"}); err != nil {
		t.Fatalf("print: %v", err)
	}
	if got := <-received; got != "^XA^FDB-002^FS^XZ" {
		t.Fatalf("payload = %q", got)
	}
	waitFor(t, func() bool { return m.Status()[0].Printed == 1 })
	if st := m.Status()[0]; st.Failed != 0 || !st.Online {
		t.Fatalf("unexpected status: %+v", st)
	}
}

// 重试耗尽后要留下失败计数与最后错误，现场才能发现打印机坏了。
func TestManager_PrintMarksFailureWhenUnreachable(t *testing.T) {
	m := testManager(t, 1) // 1 号端口没有服务
	m.dial = func(string, string, time.Duration) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}
	m.printers["p1"].cfg.Retries = 1
	m.backoff = time.Millisecond

	if err := m.Print("p1", "", map[string]any{"bobbin_number": "B-003"}); err != nil {
		t.Fatalf("print: %v", err)
	}
	waitFor(t, func() bool { return m.Status()[0].Failed == 1 })

	st := m.Status()[0]
	if st.Online || !strings.Contains(st.LastError, " refuses") && !strings.Contains(st.LastError, "refused") {
		t.Fatalf("unexpected status: %+v", st)
	}
}

// 未知打印机、未知模板必须在入队前报错，不能静默丢弃。
func TestManager_PrintRejectsUnknownPrinterAndTemplate(t *testing.T) {
	m := testManager(t, 1)
	if err := m.Print("nope", "", nil); err == nil {
		t.Fatal("unknown printer should fail")
	}
	if err := m.Print("p1", "nope", nil); err == nil {
		t.Fatal("unknown template should fail")
	}
}

// Check 只建连不发数据：ZPL 打印机收到数据就会出纸，探测不能打空标签。
func TestManager_CheckUpdatesOnlineState(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	m := testManager(t, port)

	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
		}
	}()
	st, err := m.Check("p1")
	if err != nil || !st.Online {
		t.Fatalf("check online: %+v err=%v", st, err)
	}
	ln.Close()

	if _, err := m.Check("p1"); err == nil {
		t.Fatal("closed listener should probe as offline")
	}
	if got := m.Status()[0]; got.Online {
		t.Fatalf("status should be offline after close: %+v", got)
	}
	if _, err := m.Check("nope"); err == nil {
		t.Fatal("unknown printer should error")
	}
}

// Close 必须可重复调用，关闭后不再接受打印。
func TestManager_CloseIsIdempotent(t *testing.T) {
	m := testManager(t, 1)
	m.Close()
	m.Close()
	if err := m.Print("p1", "", nil); err == nil {
		t.Fatal("print after close should fail")
	}
}

func TestManager_StatusSortedByCode(t *testing.T) {
	m, err := NewManager(&File{
		QueueSize: 1,
		Templates: map[string]string{"t": "x"},
		Printers: []Printer{
			{Code: "b", Port: 9100, TimeoutSec: 1},
			{Code: "a", Port: 9100, TimeoutSec: 1},
		},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	defer m.Close()
	st := m.Status()
	if len(st) != 2 || st[0].Code != "a" || st[1].Code != "b" {
		t.Fatalf("unexpected order: %+v", st)
	}
	if got := strconv.Itoa(st[0].Capacity); got != "1" {
		t.Fatalf("capacity = %s, want 1", got)
	}
}
