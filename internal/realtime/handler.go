package realtime

import (
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// upgrader 把 HTTP 连接升级为 WebSocket。
//
// CheckOrigin 放行全部来源：鉴权靠查询参数里的 JWT（同源页面才有），
// 而 WebSocket 的 Origin 头在反向代理后面并不可靠。若未来接入多站点，
// 应改为按配置的允许来源白名单，而不是依赖浏览器的默认同源检查。
var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin:     func(*http.Request) bool { return true },
}

// Handler 返回 WebSocket 升级处理器。
//
// 鉴权不在本函数里做：路由链上已经过 jwtMiddleware / requireUserPrincipal /
// requireActiveUser，进入这里时身份已验证。这样停用账号与设备凭证的拒绝
// 规则与其它管理接口完全一致，不会因为 WebSocket 单独实现而分叉。
func Handler(hub *Hub) gin.HandlerFunc {
	return func(c *gin.Context) {
		if hub == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"code": 503, "message": "实时推送未启用"})
			return
		}

		conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			// Upgrade 已经写过错误响应，这里只记录。
			log.Printf("⚠️  WebSocket 升级失败: %v", err)
			return
		}

		cl := hub.add(conn, c.Request.RemoteAddr)
		log.Printf("🔌 WebSocket 已连接: %s（当前 %d 个）", c.Request.RemoteAddr, hub.Count())

		go cl.writePump()
		cl.readPump() // 阻塞到连接断开

		log.Printf("🔌 WebSocket 已断开: %s（当前 %d 个）", c.Request.RemoteAddr, hub.Count())
	}
}
