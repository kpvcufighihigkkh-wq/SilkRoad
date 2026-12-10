package server

import (
	"net/http"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/internal/config"
)

// deprecationRegistry 保存「方法 + 路由模式」到废弃声明的索引（NFR-052）。
//
// 用 atomic.Value 而不是在构造时闭包捕获：边端在构造后由 main 注入配置，
// 且未来热更新清单时不需要重建路由（Gin 的路由处理器链在注册时就固定了，
// 事后 Use 不会作用于已有路由）。清单为空时索引为空表，中间件直接放行。
type deprecationRegistry struct {
	index atomic.Value // map[string]config.DeprecatedRoute
}

func newDeprecationRegistry(routes []config.DeprecatedRoute) *deprecationRegistry {
	r := &deprecationRegistry{}
	r.set(routes)
	return r
}

// set 用新清单替换索引。传入 nil 表示清空。
func (r *deprecationRegistry) set(routes []config.DeprecatedRoute) {
	index := make(map[string]config.DeprecatedRoute, len(routes))
	for _, route := range routes {
		index[route.Method+" "+route.Path] = route
	}
	r.index.Store(index)
}

// middleware 为命中清单的响应附加废弃标记。
//
// 头字段遵循接口设计文档 §9.2：Deprecation: true、Sunset（HTTP-date）、
// Link: <替代路径>; rel="successor-version"。只影响响应头，不改变状态码
// 与响应体，现有客户端无需改动即可继续调用。
func (r *deprecationRegistry) middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		index, _ := r.index.Load().(map[string]config.DeprecatedRoute)
		if len(index) == 0 {
			c.Next()
			return
		}

		route, ok := index[c.Request.Method+" "+c.FullPath()]
		// HEAD 由 Gin 复用 GET 处理器，FullPath 相同但方法不同；
		// 不额外回退会让 HEAD 探测拿不到废弃信号。
		if !ok && c.Request.Method == http.MethodHead {
			route, ok = index[http.MethodGet+" "+c.FullPath()]
		}
		if ok {
			c.Header("Deprecation", "true")
			if !route.Sunset.IsZero() {
				c.Header("Sunset", route.Sunset.UTC().Format(http.TimeFormat))
			}
			if route.Successor != "" {
				c.Header("Link", "<"+route.Successor+">; rel=\"successor-version\"")
			}
		}
		c.Next()
	}
}
