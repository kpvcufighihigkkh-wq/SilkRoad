// Package realtime 提供服务端 WebSocket 推送（ADR-13）。
//
// 设计取舍：
//   - 只做「服务端 → 浏览器」单向推送。客户端消息一律忽略，避免在
//     工控网里开出第二条写业务数据的入口。
//   - 每个连接一个有界发送缓冲。缓冲满说明该浏览器已经跟不上（或网络
//     卡死），直接断开而不是阻塞广播：一个慢消费者不能拖住所有看板。
//   - 心跳用 ping/pong：看板常年挂在大屏上，中间设备的 NAT/防火墙会
//     静默掐掉空闲连接，没有心跳时表现为「页面看着正常但再也不更新」。
package realtime

import (
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// sendBuffer 是每个连接的待发缓冲条数。
	sendBuffer = 64
	// writeWait 是单次写超时。
	writeWait = 10 * time.Second
	// pongWait 是等待客户端 pong 的最长时间。
	pongWait = 60 * time.Second
	// pingPeriod 是服务端 ping 间隔，必须小于 pongWait。
	pingPeriod = 25 * time.Second
	// maxMessageSize 限制客户端消息大小；客户端不发业务消息，足够即可。
	maxMessageSize = 1024
)

// Event 是推送给浏览器的消息。
type Event struct {
	Type string    `json:"type"`
	Data any       `json:"data,omitempty"`
	At   time.Time `json:"at"`
}

// Hub 维护全部活跃连接。
type Hub struct {
	mu      sync.RWMutex
	clients map[*client]struct{}
	now     func() time.Time
}

// NewHub 创建 Hub。
func NewHub() *Hub {
	return &Hub{clients: make(map[*client]struct{}), now: time.Now}
}

// Broadcast 向全部连接推送一条事件。
//
// 序列化只做一次；发送是非阻塞的，缓冲满的连接会被断开并记录，
// 不会让一次广播卡在某个慢客户端上。
func (h *Hub) Broadcast(eventType string, data any) {
	if h == nil {
		return
	}
	payload, err := json.Marshal(Event{Type: eventType, Data: data, At: h.now()})
	if err != nil {
		log.Printf("⚠️  WebSocket 事件序列化失败 type=%s: %v", eventType, err)
		return
	}

	h.mu.RLock()
	targets := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		select {
		case c.send <- payload:
		default:
			// 慢消费者：断开而不是丢一条消息。丢消息会让看板停在
			// 「看起来在线但数据是旧的」这种最难发现的状态。
			log.Printf("⚠️  WebSocket 客户端缓冲已满，断开: %s", c.remote)
			h.remove(c)
			_ = c.conn.Close()
		}
	}
}

// Count 返回当前连接数（供健康检查与测试）。
func (h *Hub) Count() int {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

func (h *Hub) add(conn *websocket.Conn, remote string) *client {
	c := &client{
		hub:    h,
		conn:   conn,
		send:   make(chan []byte, sendBuffer),
		remote: remote,
	}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *Hub) remove(c *client) {
	h.mu.Lock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		close(c.send)
	}
	h.mu.Unlock()
}

// client 是单个连接。
type client struct {
	hub    *Hub
	conn   *websocket.Conn
	send   chan []byte
	remote string
}

// readPump 读取与心跳。客户端不发送业务消息，读到即丢弃；
// 连接断开或协议错误时退出并注销。
func (c *client) readPump() {
	defer func() {
		c.hub.remove(c)
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMessageSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// writePump 发送事件并定期 ping。
func (c *client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case payload, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
