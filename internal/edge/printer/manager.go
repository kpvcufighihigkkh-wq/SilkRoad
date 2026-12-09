package printer

import (
	"bytes"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
	"text/template"
	"time"
)

// parseTemplate 解析一个标签模板。
func parseTemplate(name, body string) (*template.Template, error) {
	t, err := template.New(name).Parse(body)
	if err != nil {
		return nil, fmt.Errorf("模板 %s 解析失败: %w", name, err)
	}
	return t, nil
}

// Status 是一台打印机的运行状态快照。
type Status struct {
	Code      string    `json:"code"`
	Protocol  string    `json:"protocol"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	Online    bool      `json:"online"`
	LastCheck time.Time `json:"last_check"`
	LastError string    `json:"last_error,omitempty"`
	Printed   int64     `json:"printed"`
	Failed    int64     `json:"failed"`
	Queued    int       `json:"queued"`
	Capacity  int       `json:"capacity"`
}

// printerState 是一台打印机的运行时状态与任务队列。
type printerState struct {
	cfg  Printer
	jobs chan []byte

	mu        sync.Mutex
	online    bool
	lastCheck time.Time
	lastError string
	printed   int64
	failed    int64
}

// Manager 管理全部打印机：模板渲染、入队、发送、重试与状态。
//
// 每台打印机一个独立队列和消费者：某台坏掉只会堵住自己的队列，
// 不会拖住其它工位的标签。
type Manager struct {
	mu        sync.RWMutex
	printers  map[string]*printerState
	templates map[string]*template.Template
	closed    bool
	wg        sync.WaitGroup

	// dial 可在测试中替换；生产固定使用 net.DialTimeout。
	dial func(network, address string, timeout time.Duration) (net.Conn, error)
	// backoff 是重试间隔的基数，测试里可调小。
	backoff time.Duration
}

// NewManager 按配置构建管理器并启动各打印机的消费协程。
func NewManager(f *File) (*Manager, error) {
	m := &Manager{
		printers:  make(map[string]*printerState, len(f.Printers)),
		templates: make(map[string]*template.Template, len(f.Templates)),
		dial:      net.DialTimeout,
		backoff:   200 * time.Millisecond,
	}
	for name, body := range f.Templates {
		t, err := parseTemplate(name, body)
		if err != nil {
			return nil, err
		}
		m.templates[name] = t
	}
	for _, p := range f.Printers {
		st := &printerState{cfg: p, jobs: make(chan []byte, f.QueueSize)}
		m.printers[p.Code] = st
		m.wg.Add(1)
		go m.run(st)
	}
	return m, nil
}

// Print 渲染模板并入队打印。返回时只代表已入队，不代表已送达打印机；
// 送达结果看 Status 的 printed/failed 计数。
func (m *Manager) Print(code, templateName string, data any) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return fmt.Errorf("打印机管理器已关闭")
	}
	st, ok := m.printers[code]
	if !ok {
		return fmt.Errorf("打印机 %s 未配置", code)
	}

	name := templateName
	if name == "" {
		name = st.cfg.Template
	}
	if name == "" {
		return fmt.Errorf("打印机 %s 未指定模板，且没有默认模板", code)
	}
	t, ok := m.templates[name]
	if !ok {
		return fmt.Errorf("模板 %s 未定义", name)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return fmt.Errorf("模板 %s 渲染失败: %w", name, err)
	}
	if buf.Len() == 0 {
		return fmt.Errorf("模板 %s 渲染结果为空", name)
	}

	// 队列满时明确失败：静默丢标签比报错更糟——现场会以为打过了。
	select {
	case st.jobs <- buf.Bytes():
		return nil
	default:
		return fmt.Errorf("打印机 %s 队列已满（%d），请检查打印机状态", code, cap(st.jobs))
	}
}

// run 是单台打印机的消费协程。
func (m *Manager) run(st *printerState) {
	defer m.wg.Done()
	for payload := range st.jobs {
		err := m.send(st, payload)
		for attempt := 1; err != nil && attempt <= st.cfg.Retries; attempt++ {
			time.Sleep(m.backoff * time.Duration(attempt))
			err = m.send(st, payload)
		}

		st.mu.Lock()
		st.lastCheck = time.Now()
		if err != nil {
			st.failed++
			st.online = false
			st.lastError = err.Error()
		} else {
			st.printed++
			st.online = true
			st.lastError = ""
		}
		st.mu.Unlock()
	}
}

// send 通过 TCP 把渲染结果原样写给打印机。
func (m *Manager) send(st *printerState, payload []byte) error {
	addr := net.JoinHostPort(st.cfg.Host, strconv.Itoa(st.cfg.Port))
	timeout := time.Duration(st.cfg.TimeoutSec) * time.Second
	conn, err := m.dial("tcp", addr, timeout)
	if err != nil {
		return fmt.Errorf("连接打印机 %s 失败: %w", st.cfg.Code, err)
	}
	defer conn.Close()
	if err := conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if _, err := conn.Write(payload); err != nil {
		return fmt.Errorf("发送到打印机 %s 失败: %w", st.cfg.Code, err)
	}
	return nil
}

// Status 返回全部打印机的状态快照，顺序与配置一致。
func (m *Manager) Status() []Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Status, 0, len(m.printers))
	for _, st := range m.printers {
		st.mu.Lock()
		out = append(out, Status{
			Code:      st.cfg.Code,
			Protocol:  st.cfg.Protocol,
			Host:      st.cfg.Host,
			Port:      st.cfg.Port,
			Online:    st.online,
			LastCheck: st.lastCheck,
			LastError: st.lastError,
			Printed:   st.printed,
			Failed:    st.failed,
			Queued:    len(st.jobs),
			Capacity:  cap(st.jobs),
		})
		st.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

// Check 主动探测一台打印机的 TCP 端口，并刷新其在线状态。
//
// 探测只建连不发数据：ZPL 打印机收到数据就会出纸，
// 不能为了"看它在不在"打出一张空标签。
func (m *Manager) Check(code string) (Status, error) {
	m.mu.RLock()
	st, ok := m.printers[code]
	m.mu.RUnlock()
	if !ok {
		return Status{}, fmt.Errorf("打印机 %s 未配置", code)
	}

	addr := net.JoinHostPort(st.cfg.Host, strconv.Itoa(st.cfg.Port))
	conn, err := m.dial("tcp", addr, time.Duration(st.cfg.TimeoutSec)*time.Second)

	st.mu.Lock()
	st.lastCheck = time.Now()
	st.online = err == nil
	if err != nil {
		st.lastError = err.Error()
	} else {
		st.lastError = ""
	}
	st.mu.Unlock()
	if conn != nil {
		conn.Close()
	}

	for _, s := range m.Status() {
		if s.Code == code {
			return s, err
		}
	}
	return Status{}, err
}

// TemplateNames 返回已加载的模板名，按字母序。
func (m *Manager) TemplateNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.templates))
	for name := range m.templates {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Close 停止消费协程并等待队列中已入队的任务处理完。
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for _, st := range m.printers {
		close(st.jobs)
	}
	m.mu.Unlock()
	m.wg.Wait()
}
