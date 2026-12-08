package plc

import (
	"fmt"
	"sync"

	"github.com/robinson/gos7"
)

// Protocol 是 PLC 传输层的最小接口。
//
// 只有区域读写：点表的"怎么解释字节"在 decode/config 里，业务层不感知协议。
type Protocol interface {
	Connect() error
	Disconnect()
	IsConnected() bool
	ReadArea(dbNumber, start, size int) ([]byte, error)
	WriteArea(dbNumber, start int, data []byte) error
}

// NewProtocol 按设备配置创建传输层。
func NewProtocol(d DeviceConfig) (Protocol, error) {
	switch d.Protocol {
	case "", "s7":
		return newS7Protocol(d.Host, d.Port, d.Rack, d.Slot), nil
	case "simulation":
		return newSimulationProtocol(&d), nil
	default:
		return nil, fmt.Errorf("plc %s: unsupported protocol %q", d.Code, d.Protocol)
	}
}

// ---- S7 ----

type s7Protocol struct {
	addr string
	rack int
	slot int

	mu        sync.Mutex
	handler   *gos7.TCPClientHandler
	client    gos7.Client
	connected bool
}

func newS7Protocol(host string, port, rack, slot int) Protocol {
	return &s7Protocol{addr: fmt.Sprintf("%s:%d", host, port), rack: rack, slot: slot}
}

func (s *s7Protocol) Connect() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.handler != nil {
		s.handler.Close()
		s.handler = nil
		s.client = nil
	}
	h := gos7.NewTCPClientHandler(s.addr, s.rack, s.slot)
	if err := h.Connect(); err != nil {
		return fmt.Errorf("s7 connect %s: %w", s.addr, err)
	}
	s.handler = h
	s.client = gos7.NewClient(h)
	s.connected = true
	return nil
}

func (s *s7Protocol) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handler != nil {
		s.handler.Close()
	}
	s.handler = nil
	s.client = nil
	s.connected = false
}

func (s *s7Protocol) IsConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected
}

func (s *s7Protocol) ReadArea(dbNumber, start, size int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.connected || s.client == nil {
		return nil, fmt.Errorf("s7: not connected")
	}
	buf := make([]byte, size)
	if err := s.client.AGReadDB(dbNumber, start, size, buf); err != nil {
		// 一次读失败按断线处理：连不上与读失败在现场是同一类故障，
		// 交给管理器的重连循环统一退避，而不是每次轮询都撞一次超时。
		s.connected = false
		return nil, fmt.Errorf("s7 read DB%d.%d len=%d: %w", dbNumber, start, size, err)
	}
	return buf, nil
}

func (s *s7Protocol) WriteArea(dbNumber, start int, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.connected || s.client == nil {
		return fmt.Errorf("s7: not connected")
	}
	if err := s.client.AGWriteDB(dbNumber, start, len(data), data); err != nil {
		s.connected = false
		return fmt.Errorf("s7 write DB%d.%d len=%d: %w", dbNumber, start, len(data), err)
	}
	return nil
}

// ---- 仿真 ----

// simulationProtocol 在内存里维护按点表生成的字节区。
//
// 只用于开发机与自动化测试：数据按时间与地址生成，不会冒充真实 PLC 的时序。
type simulationProtocol struct {
	device    *DeviceConfig
	mu        sync.Mutex
	connected bool
	writes    map[int][]byte
	masks     map[int][]byte
}

func newSimulationProtocol(d *DeviceConfig) Protocol {
	return &simulationProtocol{device: d, writes: map[int][]byte{}, masks: map[int][]byte{}}
}

func (s *simulationProtocol) Connect() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connected = true
	return nil
}

func (s *simulationProtocol) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connected = false
}

func (s *simulationProtocol) IsConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected
}

func (s *simulationProtocol) ReadArea(dbNumber, start, size int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.connected {
		return nil, fmt.Errorf("simulation: not connected")
	}
	if start < 0 || size < 0 {
		return nil, fmt.Errorf("simulation: negative offset or size")
	}
	buf := make([]byte, size)
	copy(buf, s.generate(dbNumber, start, size))
	// 叠加客户端显式写入的字节
	if w := s.writes[dbNumber]; len(w) > 0 {
		for i := 0; i < size; i++ {
			idx := start + i
			if m := s.masks[dbNumber]; idx < len(m) && m[idx] != 0 && idx < len(w) {
				buf[i] = w[idx]
			}
		}
	}
	return buf, nil
}

func (s *simulationProtocol) WriteArea(dbNumber, start int, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.connected {
		return fmt.Errorf("simulation: not connected")
	}
	if start < 0 || len(data) == 0 {
		return fmt.Errorf("simulation: invalid write")
	}
	need := start + len(data)
	if need > len(s.writes[dbNumber]) {
		grown := make([]byte, need)
		copy(grown, s.writes[dbNumber])
		s.writes[dbNumber] = grown
	}
	if need > len(s.masks[dbNumber]) {
		grown := make([]byte, need)
		copy(grown, s.masks[dbNumber])
		s.masks[dbNumber] = grown
	}
	copy(s.writes[dbNumber][start:], data)
	for i := range data {
		s.masks[dbNumber][start+i] = 1
	}
	return nil
}

// generate 按点表产出一段字节。
//
// 不在这里伪造业务脉冲（Start/Done 之类）：仿真器只负责让字段有稳定的
// 组合形态，业务动作由测试或控制面通过 WriteArea 注入，避免"假事件"。
func (s *simulationProtocol) generate(db, start, size int) []byte {
	out := make([]byte, size)
	// 每个字段按其偏移写入固定可辨识值：整数写偏移+1，bool 交替置位，
	// 字符串写字段名。这样解码测试能精确断言，而不是靠时间抖动。
	for _, p := range ExpandPoints(s.device) {
		if p.DB != db {
			continue
		}
		rel := p.Offset - start
		if rel < 0 || rel+w(p) > size {
			continue
		}
		var v any
		switch p.Type {
		case "bool":
			v = (p.Offset%2 == 0)
		case "string":
			v = p.Field
		default:
			v = p.Offset + 1
		}
		b, err := EncodeValue(v, p.Type, p.Length, p.Bit)
		if err != nil {
			continue
		}
		copy(out[rel:], b)
	}
	return out
}
