// Package s7sim 是一个仅用于开发机/联调的西门子 S7 PLC 模拟器。
//
// 它只实现本仓库 gos7 客户端实际用到的 S7comm 子集：
//   - TPKT 分帧
//   - COTP Connection Request → Connection Confirm，以及 Data Transfer
//   - S7 Setup Communication（回显 PDU 长度）
//   - 单 item 的 DB 区 Read Var / Write Var（transport size = byte）
//
// 不实现多 item、MK/PE/PA、bit/timer/counter、SZL/CPU 状态、PDU>480 协商。
// 多做的部分无法被验证，反而会让人误以为可以拿它冒充完整 PLC。
//
// 边界：默认只应监听回环地址。它的数据按配置生成/注入，
// 指到生产中心会污染库，CLI 侧必须做回环校验。
package s7sim

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/yourusername/igh-silkroad/internal/edge/plc"
)

// Generator 生成某个 DB 的整块快照。
//
// 默认实现复用 plc 包内置的 simulation 协议（按点表生成字段）；
// 测试可以注入固定实现，避免依赖 sleep 与真实时钟。
type Generator func(db, size int, elapsed time.Duration) []byte

// Config 是模拟器的启动参数。
type Config struct {
	// Device 决定 DB 布局：区大小由 poll_groups/read_blocks 的
	// max(start+length) 推导，绝不另造一套地址。
	Device plc.DeviceConfig
	// Generate 为 nil 时按 Device 的点表生成字段。
	Generate Generator
	// TickInterval 是生成层刷新周期，默认 200ms。
	TickInterval time.Duration
	// Now 便于测试注入固定时钟，默认为 time.Now。
	Now func() time.Time
}

// AreaInfo 是控制面展示的 DB 区摘要。
type AreaInfo struct {
	DB        int  `json:"db"`
	Size      int  `json:"size"`
	HasWrites bool `json:"has_writes"`
	Generated bool `json:"generated"`
}

type area struct {
	db    int
	size  int
	base  []byte // 生成层
	write []byte // 客户端写入层
	mask  []byte // 1 = 该偏移被显式写过
	gen   bool
}

// Sim 是模拟器的运行时状态。
type Sim struct {
	mu     sync.Mutex
	areas  map[int]*area
	order  []int
	gen    Generator
	now    func() time.Time
	start  time.Time
	tick   time.Duration
	proto  plc.Protocol // 默认生成器持有的 simulation 协议
	stop   chan struct{}
	closed bool
	ticks  int64
}

// New 按设备点表建立 DB 区并准备生成层。
func New(cfg Config) (*Sim, error) {
	if cfg.Device.Code == "" {
		return nil, fmt.Errorf("s7sim: device.code is required")
	}

	areas, order, err := buildAreas(cfg.Device)
	if err != nil {
		return nil, err
	}

	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	tick := cfg.TickInterval
	if tick <= 0 {
		tick = 200 * time.Millisecond
	}

	s := &Sim{
		areas: areas,
		order: order,
		gen:   cfg.Generate,
		now:   now,
		start: now(),
		tick:  tick,
		stop:  make(chan struct{}),
	}

	if s.gen == nil {
		// 复用内置 simulation 协议：它按同一个 Device 的点表生成字段，
		// 没必要在模拟器里再写一遍生成规则。
		dev := cfg.Device
		dev.Protocol = "simulation"
		proto, err := plc.NewProtocol(dev)
		if err != nil {
			return nil, fmt.Errorf("s7sim: create simulation generator: %w", err)
		}
		if err := proto.Connect(); err != nil {
			return nil, fmt.Errorf("s7sim: connect simulation generator: %w", err)
		}
		s.proto = proto
		s.gen = func(db, size int, _ time.Duration) []byte {
			buf, err := proto.ReadArea(db, 0, size)
			if err != nil {
				// 生成失败时留空而不是 panic：模拟器是辅助进程，
				// 一次生成失败不应该把已经连上的客户端全部踢掉。
				return make([]byte, size)
			}
			return buf
		}
	}

	s.Tick()
	return s, nil
}

// buildAreas 从设备点表推导每个 DB 的区大小。
//
// 规则只有一条：区必须覆盖点表里所有地址，不预留、不缩小。
// 预留会让"越界"检测失效；缩小会让真实点表直接读失败。
func buildAreas(dev plc.DeviceConfig) (map[int]*area, []int, error) {
	sizes := make(map[int]int)

	for _, g := range dev.PollGroups {
		if g.DB <= 0 {
			return nil, nil, fmt.Errorf("s7sim: poll group %q has invalid db %d", g.Name, g.DB)
		}
		need := g.Start + g.BlockLength()
		for _, p := range plc.ExpandGroup(g) {
			if end := g.Start + p.Offset + plc.FieldWidth(p.Type, p.Length); end > need {
				need = end
			}
		}
		if need > sizes[g.DB] {
			sizes[g.DB] = need
		}
	}
	for _, b := range dev.ReadBlocks {
		if b.DB <= 0 {
			continue
		}
		if end := b.Start + b.Size; end > sizes[b.DB] {
			sizes[b.DB] = end
		}
	}
	if len(sizes) == 0 {
		return nil, nil, fmt.Errorf("s7sim: device %s has no poll_groups or read_blocks", dev.Code)
	}

	areas := make(map[int]*area, len(sizes))
	order := make([]int, 0, len(sizes))
	for db, size := range sizes {
		areas[db] = &area{
			db:    db,
			size:  size,
			base:  make([]byte, size),
			write: make([]byte, size),
			mask:  make([]byte, size),
		}
		order = append(order, db)
	}
	sortInts(order)
	return areas, order, nil
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// Start 启动生成层刷新循环。
func (s *Sim) Start() {
	go func() {
		t := time.NewTicker(s.tick)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.Tick()
			}
		}
	}()
}

// Close 停止刷新、断开默认生成器。
func (s *Sim) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.stop)
	proto := s.proto
	s.mu.Unlock()

	if proto != nil {
		proto.Disconnect()
	}
	return nil
}

// Tick 立即重算所有 DB 的生成层。控制面与测试可主动触发。
func (s *Sim) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	elapsed := s.now().Sub(s.start)
	gen := s.gen
	for _, db := range s.order {
		a := s.areas[db]
		buf := gen(db, a.size, elapsed)
		for i := 0; i < a.size; i++ {
			if i < len(buf) {
				a.base[i] = buf[i]
			} else {
				a.base[i] = 0
			}
		}
		a.gen = true
	}
	s.ticks++
}

// Snapshot 返回叠加写入层后的有效字节。
func (s *Sim) Snapshot(db, offset, size int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.areas[db]
	if !ok {
		return nil, fmt.Errorf("s7sim: db %d not configured", db)
	}
	if offset < 0 || size < 0 {
		return nil, fmt.Errorf("s7sim: negative offset or size")
	}
	// 减法判断上界：offset+size 在极端入参下会整数溢出成负数。
	if offset > a.size || size > a.size-offset {
		return nil, fmt.Errorf("s7sim: range [%d,%d) exceeds db %d size %d", offset, offset+size, db, a.size)
	}
	out := make([]byte, size)
	copy(out, a.base[offset:offset+size])
	for i := 0; i < size; i++ {
		if a.mask[offset+i] != 0 {
			out[i] = a.write[offset+i]
		}
	}
	return out, nil
}

// Write 写入任意 DB 偏移。越界直接报错，绝不扩容或静默截断。
func (s *Sim) Write(db, offset int, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.areas[db]
	if !ok {
		return fmt.Errorf("s7sim: db %d not configured", db)
	}
	if offset < 0 {
		return fmt.Errorf("s7sim: negative offset %d", offset)
	}
	if len(data) == 0 {
		return fmt.Errorf("s7sim: empty write")
	}
	if offset > a.size || len(data) > a.size-offset {
		return fmt.Errorf("s7sim: write [%d,%d) exceeds db %d size %d", offset, offset+len(data), db, a.size)
	}
	copy(a.write[offset:], data)
	for i := range data {
		a.mask[offset+i] = 1
	}
	return nil
}

// Areas 返回 DB 区摘要（按 DB 号升序）。
func (s *Sim) Areas() []AreaInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AreaInfo, 0, len(s.order))
	for _, db := range s.order {
		a := s.areas[db]
		hasWrites := false
		for _, m := range a.mask {
			if m != 0 {
				hasWrites = true
				break
			}
		}
		out = append(out, AreaInfo{DB: a.db, Size: a.size, HasWrites: hasWrites, Generated: a.gen})
	}
	return out
}

// ---- 协议层 ----

// Serve 接受连接并逐个处理，直到监听器关闭。
func (s *Sim) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-s.stop:
				return nil
			default:
			}
			return err
		}
		go s.handleConn(conn)
	}
}

func (s *Sim) handleConn(conn net.Conn) {
	defer conn.Close()
	for {
		frame, err := readTPKT(conn)
		if err != nil {
			return
		}
		if len(frame) < 7 {
			return
		}
		switch frame[5] {
		case 0xE0: // COTP Connection Request
			if _, err := conn.Write(connectionConfirm(frame)); err != nil {
				return
			}
		case 0xF0: // COTP Data Transfer
			resp := s.handlePDU(frame[7:])
			if resp == nil {
				return
			}
			if _, err := conn.Write(wrapS7(resp)); err != nil {
				return
			}
		default:
			return
		}
	}
}

func readTPKT(r io.Reader) ([]byte, error) {
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, err
	}
	if hdr[0] != 3 {
		return nil, fmt.Errorf("s7sim: bad TPKT version %d", hdr[0])
	}
	n := int(binary.BigEndian.Uint16(hdr[2:4]))
	if n < 4 || n > 4096 {
		return nil, fmt.Errorf("s7sim: bad TPKT length %d", n)
	}
	frame := make([]byte, n)
	copy(frame, hdr)
	if _, err := io.ReadFull(r, frame[4:]); err != nil {
		return nil, err
	}
	return frame, nil
}

// connectionConfirm 回 COTP CC（22 字节）。
// gos7 在 isoConnect 里要求响应恰好 22 字节且 COTP PDU 类型为 0xD0。
func connectionConfirm(cr []byte) []byte {
	cc := []byte{
		3, 0, 0, 22,
		17, 0xD0,
		0, 0, // Dst Reference（回填请求的 Src Reference）
		0, 1, // Src Reference
		0,          // Class + Options
		192, 1, 10, // TPDU size
		193, 2, 1, 0, // Src TSAP
		194, 2, 1, 2, // Dst TSAP
	}
	if len(cr) >= 10 {
		cc[6] = cr[8]
		cc[7] = cr[9]
	}
	return cc
}

func wrapS7(pdu []byte) []byte {
	out := make([]byte, 7+len(pdu))
	out[0], out[1] = 3, 0
	binary.BigEndian.PutUint16(out[2:4], uint16(len(out)))
	out[4], out[5], out[6] = 2, 0xF0, 0x80
	copy(out[7:], pdu)
	return out
}

// handlePDU 解析一条 S7 请求并构造响应 PDU。
func (s *Sim) handlePDU(pdu []byte) []byte {
	if len(pdu) < 10 || pdu[0] != 0x32 {
		return nil
	}
	paramLen := int(binary.BigEndian.Uint16(pdu[6:8]))
	if paramLen < 1 || len(pdu) < 10+paramLen {
		return nil
	}
	switch pdu[10] {
	case 0xF0:
		return s.setupResponse(pdu)
	case 0x04:
		return s.readResponse(pdu, paramLen)
	case 0x05:
		return s.writeResponse(pdu, paramLen)
	default:
		// 明确不支持的功能：返回带错误码的读响应，客户端会得到可读错误，
		// 而不是连接被无声挂起。
		return readErrorPDU(pdu, 0x01)
	}
}

// ackHeader 构造 12 字节 ACK_DATA 头（含 error class/code）。
func ackHeader(req []byte, paramLen, dataLen int) []byte {
	h := make([]byte, 12)
	h[0] = 0x32
	h[1] = 0x03
	h[4] = req[4]
	h[5] = req[5]
	binary.BigEndian.PutUint16(h[6:8], uint16(paramLen))
	binary.BigEndian.PutUint16(h[8:10], uint16(dataLen))
	return h
}

func (s *Sim) setupResponse(req []byte) []byte {
	pduLen := 480
	if len(req) >= 18 {
		if n := int(binary.BigEndian.Uint16(req[16:18])); n > 0 && n < pduLen {
			pduLen = n
		}
	}
	out := ackHeader(req, 8, 0)
	out = append(out, 0xF0, 0, 0, 1, 0, 1, byte(pduLen>>8), byte(pduLen))
	return out
}

func (s *Sim) readResponse(req []byte, paramLen int) []byte {
	if paramLen < 12 || len(req) < 24 {
		return readErrorPDU(req, 0x01)
	}
	n := int(binary.BigEndian.Uint16(req[16:18]))
	db := int(binary.BigEndian.Uint16(req[18:20]))
	areaType := req[20]
	addr := int(req[21])<<16 | int(req[22])<<8 | int(req[23])
	start := addr >> 3 // 地址按 bit 偏移编码

	// 只支持 DB 区与 byte 传输；其它区明确报"地址非法"。
	if areaType != 0x84 || n < 0 {
		return readErrorPDU(req, 0x05)
	}
	data, err := s.read(db, start, n)
	if err != nil {
		return readErrorPDU(req, 0x05)
	}

	out := ackHeader(req, 2, 4+n)
	out = append(out, 0x04, 0x01) // 参数：Read Var，1 个 item
	out = append(out, 0xFF, 0x04) // 数据：OK，transport size = byte
	out = append(out, byte(n*8>>8), byte(n*8))
	out = append(out, data...)
	return out
}

func readErrorPDU(req []byte, code byte) []byte {
	out := ackHeader(req, 2, 4)
	out = append(out, 0x04, 0x01, code, 0, 0, 0)
	return out
}

func (s *Sim) writeResponse(req []byte, paramLen int) []byte {
	if paramLen < 12 || len(req) < 28 {
		return writeStatusPDU(req, 0x01)
	}
	n := int(binary.BigEndian.Uint16(req[16:18]))
	db := int(binary.BigEndian.Uint16(req[18:20]))
	areaType := req[20]
	addr := int(req[21])<<16 | int(req[22])<<8 | int(req[23])
	start := addr >> 3

	if areaType != 0x84 || n < 0 || len(req) < 28+n {
		return writeStatusPDU(req, 0x05)
	}
	if err := s.Write(db, start, req[28:28+n]); err != nil {
		return writeStatusPDU(req, 0x05)
	}
	return writeStatusPDU(req, 0xFF)
}

// writeStatusPDU 构造 22 字节写响应；gos7 要求 len==22 且 return code 为 0xFF。
func writeStatusPDU(req []byte, code byte) []byte {
	out := ackHeader(req, 2, 1)
	out = append(out, 0x05, 0x01, code)
	return out
}

// read 供协议层与控制面共用同一套边界检查。
func (s *Sim) read(db, start, size int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.areas[db]
	if !ok {
		return nil, fmt.Errorf("s7sim: db %d not configured", db)
	}
	if start < 0 || size < 0 || start > a.size || size > a.size-start {
		return nil, fmt.Errorf("s7sim: read [%d,%d) exceeds db %d size %d", start, start+size, db, a.size)
	}
	out := make([]byte, size)
	copy(out, a.base[start:start+size])
	for i := 0; i < size; i++ {
		if a.mask[start+i] != 0 {
			out[i] = a.write[start+i]
		}
	}
	return out, nil
}
