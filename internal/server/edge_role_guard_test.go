package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yourusername/igh-silkroad/internal/database/ent"
)

// newEdgeGuardedToken 建一个本地用户并签发仅含该用户的 token。
//
// 直接用本地 UUID 签发而不是走 /v1/login：本文件要钉的是「鉴权中间件如何处理
// 一个已签发 token」，与登录路径解耦，失败时能直接归因到中间件。
func newEdgeGuardedToken(t *testing.T, srv *EdgeServer, u *ent.User) string {
	t.Helper()

	token, err := srv.jwtAuth.GenerateToken(u.ID.String(), u.Username, []string{string(u.Role)})
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	return token
}

func doEdgeRequest(t *testing.T, srv *EdgeServer, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()

	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}

	req := httptest.NewRequest(method, path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)
	return w
}

func decodeEdgeError(t *testing.T, w *httptest.ResponseRecorder) (int, string) {
	t.Helper()

	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是预期 JSON: %v; body=%s", err, w.Body.String())
	}
	return resp.Code, resp.Message
}

// viewer 不得写入工位业务接口。
func TestEdgeRoleGuard_ViewerCannotWrite(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "viewer-1", "secret123", "viewer")
	token := newEdgeGuardedToken(t, srv, u)

	w := doEdgeRequest(t, srv, http.MethodPost, "/v1/lots", token, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", w.Code, w.Body.String())
	}

	code, _ := decodeEdgeError(t, w)
	if code != 20004 {
		t.Errorf("code = %d, want 20004", code)
	}
}

// viewer 的只读请求必须仍然可用：边端看板账号只读不写。
func TestEdgeRoleGuard_ViewerCanRead(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "viewer-read", "secret123", "viewer")
	token := newEdgeGuardedToken(t, srv, u)

	w := doEdgeRequest(t, srv, http.MethodGet, "/v1/doffing", token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

// operator 必须穿过角色守卫抵达 handler。
//
// 空请求体不会触达业务写入（handler 首行 binding 失败返回 400），
// 这正好证明「不是被 401/403 挡在中间件」。
func TestEdgeRoleGuard_OperatorPassesToHandler(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "op-write", "secret123", "operator")
	token := newEdgeGuardedToken(t, srv, u)

	w := doEdgeRequest(t, srv, http.MethodPost, "/v1/lots", token, "")
	if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
		t.Fatalf("operator 被身份/角色守卫拦截: status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400（应抵达 handler 后因参数报错）; body=%s", w.Code, w.Body.String())
	}
}

// 登录后账号被停用：已签发的 token 必须在下一请求立即失效（403）。
func TestEdgeRoleGuard_DeactivatedTokenRejectedImmediately(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "op-soon-disabled", "secret123", "operator")
	token := newEdgeGuardedToken(t, srv, u)

	// 停用前先确认 token 可用，否则 403 不能归因于停用
	if w := doEdgeRequest(t, srv, http.MethodGet, "/v1/doffing", token, ""); w.Code != http.StatusOK {
		t.Fatalf("停用前请求已失败（status=%d），测试前提不成立", w.Code)
	}

	if err := client.User.UpdateOneID(u.ID).SetIsActive(false).Exec(context.Background()); err != nil {
		t.Fatalf("停用用户失败: %v", err)
	}

	w := doEdgeRequest(t, srv, http.MethodGet, "/v1/doffing", token, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", w.Code, w.Body.String())
	}
	if code, _ := decodeEdgeError(t, w); code != 20004 {
		t.Errorf("code = %d, want 20004", code)
	}
}

// 账号被删除：token 指向的用户已不存在，必须 401（身份无法证实）。
func TestEdgeRoleGuard_DeletedTokenRejected(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "op-deleted", "secret123", "operator")
	token := newEdgeGuardedToken(t, srv, u)

	if err := client.User.DeleteOneID(u.ID).Exec(context.Background()); err != nil {
		t.Fatalf("删除用户失败: %v", err)
	}

	w := doEdgeRequest(t, srv, http.MethodGet, "/v1/doffing", token, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", w.Code, w.Body.String())
	}
	if code, _ := decodeEdgeError(t, w); code != 20001 {
		t.Errorf("code = %d, want 20001", code)
	}
}

// 无 token / 非法 token 的错误码必须可区分：20001 vs 20002。
func TestEdgeRoleGuard_MissingAndInvalidToken(t *testing.T) {
	srv, _ := newEdgeLoginTestServer(t)

	w := doEdgeRequest(t, srv, http.MethodGet, "/v1/doffing", "", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无 token status = %d, want 401", w.Code)
	}
	if code, _ := decodeEdgeError(t, w); code != 20001 {
		t.Errorf("无 token code = %d, want 20001", code)
	}

	w = doEdgeRequest(t, srv, http.MethodGet, "/v1/doffing", "not-a-jwt", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("非法 token status = %d, want 401", w.Code)
	}
	if code, _ := decodeEdgeError(t, w); code != 20002 {
		t.Errorf("非法 token code = %d, want 20002", code)
	}
}

// 设备凭证（DeviceID 非空）不得当作人类用户访问边端业务接口。
func TestEdgeRoleGuard_DeviceTokenRejected(t *testing.T) {
	srv, _ := newEdgeLoginTestServer(t)

	deviceToken, err := srv.jwtAuth.GenerateEdgeToken("edge-001")
	if err != nil {
		t.Fatalf("GenerateEdgeToken failed: %v", err)
	}

	w := doEdgeRequest(t, srv, http.MethodGet, "/v1/doffing", deviceToken, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（设备凭证不得访问业务接口）; body=%s", w.Code, w.Body.String())
	}
}
