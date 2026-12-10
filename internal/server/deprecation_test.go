package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/internal/config"
)

// formatTestAnswerHeader 构造带一条废弃路由的测试引擎。
func newDeprecationTestRouter(routes []config.DeprecatedRoute) (*gin.Engine, *deprecationRegistry) {
	gin.SetMode(gin.TestMode)
	reg := newDeprecationRegistry(routes)
	router := gin.New()
	router.Use(reg.middleware())
	ok := func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) }
	router.GET("/v1/old", ok)
	// Gin 不为 GET 路由自动提供 HEAD；显式注册一条，用于验证方法回退。
	router.HEAD("/v1/old", ok)
	router.GET("/v1/new", ok)
	return router, reg
}

// 命中清单时附加三个头；未命中的路由完全不受影响。
func TestDeprecationMiddlewareAddsHeaders(t *testing.T) {
	sunset := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	router, _ := newDeprecationTestRouter([]config.DeprecatedRoute{{
		Method:    "GET",
		Path:      "/v1/old",
		Sunset:    sunset,
		Successor: "/v2/old",
	}})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/old", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200（标记不得改变响应语义）", rec.Code)
	}
	if got := rec.Header().Get("Deprecation"); got != "true" {
		t.Errorf("Deprecation = %q, want true", got)
	}
	gotSunset, err := http.ParseTime(rec.Header().Get("Sunset"))
	if err != nil || !gotSunset.Equal(sunset) {
		t.Errorf("Sunset = %q (%v), want %s", rec.Header().Get("Sunset"), err, sunset.Format(http.TimeFormat))
	}
	if got := rec.Header().Get("Link"); got != `</v2/old>; rel="successor-version"` {
		t.Errorf("Link = %q", got)
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/new", nil))
	for _, header := range []string{"Deprecation", "Sunset", "Link"} {
		if got := rec.Header().Get(header); got != "" {
			t.Errorf("未废弃路由不应带 %s，得到 %q", header, got)
		}
	}
}

// HEAD 复用 GET 处理器，也必须拿到废弃标记，否则探测脚本会漏报。
func TestDeprecationMiddlewareHeadFallsBackToGet(t *testing.T) {
	router, _ := newDeprecationTestRouter([]config.DeprecatedRoute{{
		Method: "GET",
		Path:   "/v1/old",
	}})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/v1/old", nil))

	if rec.Header().Get("Deprecation") != "true" {
		t.Fatalf("HEAD 未命中废弃标记: %v", rec.Header())
	}
}

// 空清单必须是零开销的直通；重新 set 后应按新清单匹配。
func TestDeprecationRegistrySetReplacesRoutes(t *testing.T) {
	router, reg := newDeprecationTestRouter(nil)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/old", nil))
	if rec.Header().Get("Deprecation") != "" {
		t.Fatal("空清单不应标记")
	}

	reg.set([]config.DeprecatedRoute{{Method: "GET", Path: "/v1/new"}})

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/old", nil))
	if rec.Header().Get("Deprecation") != "" {
		t.Error("旧清单中的路由不应再被标记")
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/new", nil))
	if rec.Header().Get("Deprecation") != "true" {
		t.Error("新清单中的路由应被标记")
	}
}
