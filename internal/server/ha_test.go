package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// newHATestServer 装配生产路由（真实内存库）。
func newHATestServer(t *testing.T) *CenterServer {
	t.Helper()
	return newCenterServerForTest(t, newServerTestClient(t))
}

// 默认单机模式是 RW：不安装 SilkGuard 时行为与引入 HA 之前一致。
func TestHADefaultsToWritable(t *testing.T) {
	srv := newHATestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/internal/mode", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /internal/mode = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !srv.haWritable.Load() {
		t.Fatal("默认必须是 RW 模式")
	}
}

// standby 后写请求一律 503，activate 后恢复；GET 查询不受影响。
func TestHAStandbyBlocksWrites(t *testing.T) {
	srv := newHATestServer(t)

	post := func(path string) int {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.RemoteAddr = "127.0.0.1:50000"
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := post("/internal/ha/standby"); code != http.StatusOK {
		t.Fatalf("standby = %d, want 200", code)
	}
	if srv.haWritable.Load() {
		t.Fatal("standby 后必须是 RO 模式")
	}

	// 登录也是写请求：备机不该接受边端流量，503 让调用方尽快切换。
	if code := post("/v1/login"); code != http.StatusServiceUnavailable {
		t.Errorf("RO 模式下 POST /v1/login = %d, want 503", code)
	}

	if code := post("/internal/ha/activate"); code != http.StatusOK {
		t.Fatalf("activate = %d, want 200", code)
	}
	if !srv.haWritable.Load() {
		t.Fatal("activate 后必须恢复 RW")
	}
}

// HA 控制接口只接受本机回环：这是能改变读写模式的入口，不能暴露给生产网。
func TestHARejectsNonLoopback(t *testing.T) {
	srv := newHATestServer(t)

	req := httptest.NewRequest(http.MethodPost, "/internal/ha/standby", nil)
	req.RemoteAddr = "203.0.113.9:50000"
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("非回环调用 = %d, want 403", rec.Code)
	}
	if !srv.haWritable.Load() {
		t.Fatal("被拒绝的调用不得改变模式")
	}
}
