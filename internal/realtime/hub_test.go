package realtime_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/yourusername/igh-silkroad/internal/realtime"
)

func newWSServer(t *testing.T) (*realtime.Hub, func() string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	hub := realtime.NewHub()
	router := gin.New()
	router.GET("/ws", realtime.Handler(hub))
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	return hub, func() string {
		return "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	}
}

// 广播的事件必须按原样送达已连接客户端。
func TestHub_BroadcastDeliversEvent(t *testing.T) {
	hub, url := newWSServer(t)

	conn, _, err := websocket.DefaultDialer.Dial(url(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	// 等连接注册完成：Dial 返回后服务端 handler 可能仍在注册途中。
	deadline := time.Now().Add(2 * time.Second)
	for hub.Count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.Count() != 1 {
		t.Fatalf("hub clients = %d, want 1", hub.Count())
	}

	hub.Broadcast("data.applied", map[string]any{"applied": 3})

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var ev struct {
		Type string         `json:"type"`
		Data map[string]any `json:"data"`
		At   time.Time      `json:"at"`
	}
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if ev.Type != "data.applied" {
		t.Errorf("type = %q, want data.applied", ev.Type)
	}
	if ev.Data["applied"] != float64(3) {
		t.Errorf("data = %+v", ev.Data)
	}
	if ev.At.IsZero() {
		t.Error("At 未填写")
	}
}

// 客户端断开后必须从 Hub 注销，否则看板重连会累积幽灵连接。
func TestHub_UnregistersOnDisconnect(t *testing.T) {
	hub, url := newWSServer(t)

	conn, _, err := websocket.DefaultDialer.Dial(url(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for hub.Count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	conn.Close()

	deadline = time.Now().Add(3 * time.Second)
	for hub.Count() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.Count() != 0 {
		t.Fatalf("断开后仍有 %d 个连接", hub.Count())
	}
}
