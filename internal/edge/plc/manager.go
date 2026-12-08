package plc

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Event 是一次点表读取的结果，进入缓冲队列后由业务层消费。
type Event struct {
	Device  string         `json:"device"`
	Group   string         `json:"group"`
	DB      int            `json:"db"`
	Values  map[string]any `json:"values"`  // 本次完整快照
	Changed map[string]any `json:"changed"` // 本次发生变化的部分
	ReadMs  int64          `json:"read_ms"`
	At      time.Time      `json:"at"`
}

// DeviceStatus 是对外暴露的单台设备状态。
type DeviceStatus struct {
	Code        string    `json:"code"`
	Host        string    `json:"host"`
	Port        int       `json:"port"`
	Protocol    string    `json:"protocol"`
	Connected   bool      `json:"connected"`
	LastError   string    `json:"last_error,omitempty"`
	LastReadMs  int64     `json:"last_read_ms"`
	ReadErrors  int64     `json:"read_errors"`
	Reconnects  int64     `json:"reconnects"`
	LastEventAt time.Time `json:"last_event_at"`
}

// Options 是管理器装配参数。
type Options struct {
	// OnEvent 在每次分组读到变化时调用（在采集 goroutine 内，必须快速返回）。
	OnEvent func(Event)
	// OnConnect 在每次连接成功或失败后调用，便于运维日志。
	OnConnect func(device string, err error)
	// NewProtocol 允许测试注入假协议；为空时按设备配置创建。
	NewProtocol func(DeviceConfig) (Protocol, error)
	// MinBackoff/MaxBackoff 是重连退避区间，0 时用 1s/30s。
	MinBackoff time.Duration
	MaxBackoff time.Duration
}

// Manager 管理单进程内的多台 PLC（EDGE-004）。
type Manager struct {
	opts    Options
	devices []*deviceState

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

type deviceState struct {
	cfg DeviceConfig

	mu          sync.Mutex
	proto       Protocol
	connected   bool
	lastErr     string
	lastReadMs  int64
	readErrors  int64
	reconnects  int64
	lastEventAt time.Time
	lastValues  map[string]any
}

// NewManager 校验并装配管理器。设备为空是允许的（边端未接 PLC）。
func NewManager(devices []DeviceConfig, opts Options) (*Manager, error) {
	if opts.NewProtocol == nil {
		opts.NewProtocol = NewProtocol
	}
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = time.Second
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 30 * time.Second
	}
	if opts.MaxBackoff < opts.MinBackoff {
		opts.MaxBackoff = opts.MinBackoff
	}

	devices = append([]DeviceConfig(nil), devices...)
	SortDevices(devices)
	if err := ValidateDevices(devices); err != nil {
		return nil, err
	}

	m := &Manager{opts: opts}
	for _, d := range devices {
		m.devices = append(m.devices, &deviceState{cfg: d, lastValues: map[string]any{}})
	}
	return m, nil
}

// Start 启动所有设备的采集。ctx 取消即停止。
func (m *Manager) Start(ctx context.Context) {
	m.once.Do(func() {
		m.ctx, m.cancel = context.WithCancel(ctx)
		for _, d := range m.devices {
			m.wg.Add(1)
			go func(d *deviceState) {
				defer m.wg.Done()
				m.runDevice(d)
			}(d)
		}
	})
}

// Stop 停止采集并等待 goroutine 退出。
func (m *Manager) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
}

func (m *Manager) ctxDone() bool {
	if m.ctx == nil {
		return true
	}
	select {
	case <-m.ctx.Done():
		return true
	default:
		return false
	}
}

// runDevice 是单台设备的采集循环。
//
// 连接与轮询放在同一个 goroutine：断线时连接失败就按指数退避等待，
// 不会同时存在 N 个轮询 goroutine 各撞一次超时。
func (m *Manager) runDevice(d *deviceState) {
	backoff := m.opts.MinBackoff
	// 每个分组记录下次到期时刻；首次立即读。
	due := make(map[string]time.Time)
	// 间隔为 0 的分组按 500ms 兜底，避免忙等。
	interval := func(g PollGroup) time.Duration {
		if g.IntervalMs <= 0 {
			return 500 * time.Millisecond
		}
		return time.Duration(g.IntervalMs) * time.Millisecond
	}

	for {
		if m.ctxDone() {
			d.disconnect()
			return
		}

		if !d.isConnected() {
			if err := m.connect(d); err != nil {
				m.notifyConnect(d.cfg.Code, err)
				if !m.sleep(backoff) {
					d.disconnect()
					return
				}
				backoff *= 2
				if backoff > m.opts.MaxBackoff {
					backoff = m.opts.MaxBackoff
				}
				continue
			}
			m.notifyConnect(d.cfg.Code, nil)
			backoff = m.opts.MinBackoff
		}
		now := time.Now()
		var wait time.Duration = -1
		var nextGroup *PollGroup
		var nextDue time.Time
		for i := range d.cfg.PollGroups {
			g := d.cfg.PollGroups[i]
			t, ok := due[g.Name]
			if !ok || !now.Before(t) {
				nextGroup = &g
				nextDue = time.Time{}
				break
			}
			if wait < 0 || t.Sub(now) < wait {
				wait = t.Sub(now)
				nextDue = t
			}
		}

		if nextGroup == nil {
			// 没有到期分组：睡到最近一个到期时刻
			if wait < 0 {
				wait = time.Second
			}
			if !m.sleep(wait) {
				d.disconnect()
				return
			}
			continue
		}

		g := *nextGroup
		start := time.Now()
		data, err := d.readArea(g.DB, g.Start, g.BlockLength())
		elapsed := time.Since(start).Milliseconds()
		if err != nil {
			d.markReadError(err, elapsed)
			// 读失败即视为断线。断开后先退避再重连：
			// 链路半死时"连得上但读不了"很常见，不退避会让采集循环
			// 以满速反复重连，既刷爆日志也拖垮 PLC 连接槽。
			d.disconnect()
			if !m.sleep(backoff) {
				return
			}
			backoff *= 2
			if backoff > m.opts.MaxBackoff {
				backoff = m.opts.MaxBackoff
			}
			continue
		}
		d.markReadOK(elapsed)
		backoff = m.opts.MinBackoff
		if ev, ok := m.decodeGroup(d, g, data); ok {
			d.touchEvent(ev.At)
			if m.opts.OnEvent != nil {
				m.opts.OnEvent(ev)
			}
		}
		due[g.Name] = time.Now().Add(interval(g))
		_ = nextDue
	}
}

// decodeGroup 解码字段、比较变化，只在有变化时返回事件。
func (m *Manager) decodeGroup(d *deviceState, g PollGroup, data []byte) (Event, bool) {
	changed := make(map[string]any)
	values := make(map[string]any)
	for _, p := range ExpandPoints(&d.cfg) {
		if p.Group != g.Name {
			continue
		}
		end := p.Offset + w(p)
		if p.Offset < 0 || end > len(data) {
			continue
		}
		v, err := DecodeValue(data[p.Offset:end], p.Type, p.Length, p.Bit)
		if err != nil {
			continue
		}
		key := p.Key()
		values[key] = v

		d.mu.Lock()
		prev, existed := d.lastValues[key]
		if !existed || !valuesEqual(prev, v) {
			d.lastValues[key] = v
			changed[key] = v
		}
		d.mu.Unlock()
	}
	if len(changed) == 0 {
		return Event{}, false
	}
	return Event{
		Device: d.cfg.Code, Group: g.Name, DB: g.DB,
		Values: values, Changed: changed, At: time.Now(),
	}, true
}

func valuesEqual(a, b any) bool {
	if fa, ok := toFloatOK(a); ok {
		if fb, ok := toFloatOK(b); ok {
			return fa == fb
		}
	}
	return a == b
}

func toFloatOK(v any) (float64, bool) {
	switch n := v.(type) {
	case int, int8, int16, int32, int64, uint8, uint16, uint32, uint64, float32, float64:
		return toFloat(n), true
	default:
		return 0, false
	}
}

func (m *Manager) connect(d *deviceState) error {
	proto, err := m.opts.NewProtocol(d.cfg)
	if err != nil {
		return err
	}
	if err := proto.Connect(); err != nil {
		return err
	}
	d.mu.Lock()
	d.proto = proto
	d.connected = true
	d.lastErr = ""
	d.reconnects++
	d.mu.Unlock()
	return nil
}

// sleep 等待 d 或 ctx 结束；返回 false 表示 ctx 已取消。
func (m *Manager) sleep(d time.Duration) bool {
	if m.ctx == nil {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-m.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (m *Manager) notifyConnect(device string, err error) {
	if m.opts.OnConnect != nil {
		m.opts.OnConnect(device, err)
	}
}

func (d *deviceState) isConnected() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.connected && d.proto != nil && d.proto.IsConnected()
}

func (d *deviceState) readArea(db, start, size int) ([]byte, error) {
	d.mu.Lock()
	proto := d.proto
	d.mu.Unlock()
	if proto == nil {
		return nil, fmt.Errorf("plc %s: not connected", d.cfg.Code)
	}
	return proto.ReadArea(db, start, size)
}

func (d *deviceState) disconnect() {
	d.mu.Lock()
	proto := d.proto
	d.proto = nil
	d.connected = false
	d.mu.Unlock()
	if proto != nil {
		proto.Disconnect()
	}
}

func (d *deviceState) markReadError(err error, elapsed int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastErr = err.Error()
	d.readErrors++
	d.lastReadMs = elapsed
}

func (d *deviceState) markReadOK(elapsed int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastReadMs = elapsed
}

func (d *deviceState) touchEvent(at time.Time) {
	d.mu.Lock()
	d.lastEventAt = at
	d.mu.Unlock()
}

// Status 返回所有设备的运行状态（按编码排序）。
func (m *Manager) Status() []DeviceStatus {
	out := make([]DeviceStatus, 0, len(m.devices))
	for _, d := range m.devices {
		d.mu.Lock()
		connected := d.connected && d.proto != nil && d.proto.IsConnected()
		out = append(out, DeviceStatus{
			Code: d.cfg.Code, Host: d.cfg.Host, Port: d.cfg.Port,
			Protocol: protoName(d.cfg.Protocol),
			Connected: connected, LastError: d.lastErr,
			LastReadMs: d.lastReadMs, ReadErrors: d.readErrors,
			Reconnects: d.reconnects, LastEventAt: d.lastEventAt,
		})
		d.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

// Values 返回某台设备最近一次解码出的全部字段。
func (m *Manager) Values(code string) map[string]any {
	for _, d := range m.devices {
		if d.cfg.Code != code {
			continue
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		out := make(map[string]any, len(d.lastValues))
		for k, v := range d.lastValues {
			out[k] = v
		}
		return out
	}
	return nil
}

func protoName(p string) string {
	if p == "" {
		return "s7"
	}
	return p
}
