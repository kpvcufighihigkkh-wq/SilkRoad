package s7sim

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/yourusername/igh-silkroad/internal/edge/plc"
)

// startSim 起一个监听回环的模拟器并返回地址。
func startSim(t *testing.T, dev plc.DeviceConfig) (*Sim, string) {
	t.Helper()
	sim, err := New(Config{Device: dev, Generate: func(db, size int, _ time.Duration) []byte {
		return make([]byte, size) // 固定全零，断言由写入注入决定
	}})
	if err != nil {
		t.Fatalf("new sim: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go sim.Serve(ln)
	t.Cleanup(func() {
		_ = sim.Close()
		_ = ln.Close()
	})
	return sim, ln.Addr().String()
}

// 真实 gos7 客户端连模拟器读一块 DB：这是 EDGE-001 的端到端最小证据。
func TestS7Client_ReadsSimulatedDB(t *testing.T) {
	dev := plc.DeviceConfig{
		Code: "sim", Host: "127.0.0.1", Port: 102, Protocol: "s7",
		PollGroups: []plc.PollGroup{{
			Name: "g", DB: 1, Start: 0, Length: 8,
			Points: []plc.Point{
				{Name: "A", Offset: 0, Type: "uint16"},
				{Name: "B", Offset: 2, Type: "uint16"},
			},
		}},
	}
	sim, addr := startSim(t, dev)

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	var p int
	fmt.Sscanf(port, "%d", &p)
	dev.Host, dev.Port = host, p

	proto, err := plc.NewProtocol(dev)
	if err != nil {
		t.Fatalf("new protocol: %v", err)
	}
	if err := proto.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer proto.Disconnect()

	// 控制面写入后，客户端应读到同样的值
	if err := sim.Write(1, 0, []byte{0x00, 0x2A, 0x01, 0x00}); err != nil {
		t.Fatalf("write sim: %v", err)
	}
	buf, err := proto.ReadArea(1, 0, 8)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if buf[1] != 0x2A || buf[2] != 0x01 {
		t.Fatalf("读取内容不符: % X", buf)
	}

	// 越界读必须报错而不是返回截断数据
	if _, err := proto.ReadArea(1, 4, 8); err == nil {
		t.Fatal("越界读应报错")
	}
}

// 写 DB：gos7 走 Write Var，模拟器回写成功并叠加到读取结果。
func TestS7Client_WritesSimulatedDB(t *testing.T) {
	dev := plc.DeviceConfig{
		Code: "sim", Protocol: "s7",
		PollGroups: []plc.PollGroup{{
			Name: "g", DB: 2, Start: 0, Length: 4,
			Points: []plc.Point{{Name: "X", Offset: 0, Type: "uint16"}},
		}},
	}
	sim, addr := startSim(t, dev)
	host, port, _ := net.SplitHostPort(addr)
	var p int
	fmt.Sscanf(port, "%d", &p)
	dev.Host, dev.Port = host, p

	proto, err := plc.NewProtocol(dev)
	if err != nil {
		t.Fatalf("new protocol: %v", err)
	}
	if err := proto.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer proto.Disconnect()

	if err := proto.WriteArea(2, 0, []byte{0xAB, 0xCD}); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := sim.Snapshot(2, 0, 2)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got[0] != 0xAB || got[1] != 0xCD {
		t.Fatalf("模拟器未收到写入: % X", got)
	}
}
