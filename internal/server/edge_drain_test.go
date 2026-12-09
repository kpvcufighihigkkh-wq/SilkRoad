package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 排空期间写请求返回 503、只读接口仍可用；Resume 后恢复（EDGE-085）。
func TestEdgeDrainBlocksWrites(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t) // 无白名单，便于观察状态码

	srv.Drain(context.Background())

	post := httptest.NewRequest(http.MethodPost, "/v1/login",
		http.NoBody)
	post.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, post)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("排空期间 POST = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("503 应带 Retry-After 头")
	}

	// 只读接口不受影响。
	health := httptest.NewRequest(http.MethodGet, "/health", nil)
	health.RemoteAddr = "127.0.0.1:1234"
	hrec := httptest.NewRecorder()
	srv.router.ServeHTTP(hrec, health)
	if hrec.Code != http.StatusOK {
		t.Fatalf("排空期间 GET /health = %d, want 200", hrec.Code)
	}

	srv.Resume()

	after := httptest.NewRequest(http.MethodPost, "/v1/login", http.NoBody)
	after.RemoteAddr = "127.0.0.1:1234"
	arec := httptest.NewRecorder()
	srv.router.ServeHTTP(arec, after)
	if arec.Code == http.StatusServiceUnavailable {
		t.Fatal("Resume 后写请求不应再被排空拦截")
	}
}

// 没有在途请求时 Drain 立即返回，不空等。
func TestEdgeDrainReturnsWhenIdle(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t)

	start := time.Now()
	srv.Drain(context.Background())
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("无在途请求时 Drain 耗时 %s，应立即返回", elapsed)
	}
	srv.Resume()
}

// 未接入检查器时手动触发接口返回 503。
func TestEdgeOTAUpdateCheckUnavailable(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t)
	u := seedEdgeUser(t, srv.client, "op-line1", "secret123", "operator")

	token, err := srv.jwtAuth.GenerateToken(u.ID.String(), "op-line1", []string{"operator"})
	if err != nil {
		t.Fatalf("生成 token: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/sync/ota-check", http.NoBody)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未接入检查器时 POST /v1/sync/ota-check = %d, want 503; body=%s",
			rec.Code, rec.Body.String())
	}
}
