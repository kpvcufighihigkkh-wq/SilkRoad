package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// newEdgeLoginTestServer 用生产构造函数装配边端路由。
//
// 登录是公开路由，但路由表由 NewEdgeServer 一次性注册，因此这里直接走生产
// 路由，避免自建一条与生产不一致的最小路由而钉不住真实挂载位置。
func newEdgeLoginTestServer(t *testing.T) (*EdgeServer, *ent.Client) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	client := newServerTestClient(t)
	srv := NewEdgeServer(client, "edge-001", "http://center.invalid", "test-secret", "", 0)
	return srv, client
}

// seedEdgeUser 经 UserService 建档，保证测试账号与生产走同一套哈希逻辑。
func seedEdgeUser(t *testing.T, client *ent.Client, username, password, role string) *ent.User {
	t.Helper()

	if _, err := service.NewUserService(client).CreateUser(context.Background(), "admin", &service.CreateUserRequest{
		Username: username,
		Password: password,
		RealName: "边端用户",
		Role:     role,
	}); err != nil {
		t.Fatalf("CreateUser(%s) failed: %v", username, err)
	}

	u, err := client.User.Query().Where(user.UsernameEQ(username)).Only(context.Background())
	if err != nil {
		t.Fatalf("reload user %s: %v", username, err)
	}
	return u
}

func postEdgeLogin(t *testing.T, srv *EdgeServer, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/v1/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)
	return w
}

type edgeLoginResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Token string `json:"token"`
		User  struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			FullName string `json:"full_name"`
			Role     string `json:"role"`
			EdgeID   string `json:"edge_id"`
		} `json:"user"`
	} `json:"data"`
}

// 本地 operator 必须能登录，且 JWT 的身份来自本地 users 表。
func TestEdgeLogin_SuccessUsesLocalUser(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "op-line1", "secret123", "operator")

	w := postEdgeLogin(t, srv, `{"username":"op-line1","password":"secret123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	var resp edgeLoginResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是预期 JSON: %v; body=%s", err, w.Body.String())
	}
	if resp.Code != 0 {
		t.Errorf("code = %d, want 0", resp.Code)
	}
	if resp.Data.Token == "" {
		t.Fatal("响应缺少 token")
	}
	if resp.Data.User.ID != u.ID.String() {
		t.Errorf("data.user.id = %q, want %q（必须是本地 users 表 UUID）", resp.Data.User.ID, u.ID.String())
	}
	if resp.Data.User.Username != "op-line1" {
		t.Errorf("data.user.username = %q, want op-line1", resp.Data.User.Username)
	}
	if resp.Data.User.FullName != u.FullName {
		t.Errorf("data.user.full_name = %q, want %q", resp.Data.User.FullName, u.FullName)
	}
	if resp.Data.User.Role != "operator" {
		t.Errorf("data.user.role = %q, want operator", resp.Data.User.Role)
	}
	if resp.Data.User.EdgeID != "edge-001" {
		t.Errorf("data.user.edge_id = %q, want edge-001（工位 UI 依赖该字段）", resp.Data.User.EdgeID)
	}

	claims, err := srv.jwtAuth.ParseToken(resp.Data.Token)
	if err != nil {
		t.Fatalf("解析 token 失败: %v", err)
	}
	if claims.UserID != u.ID.String() {
		t.Errorf("JWT user_id = %q, want %q", claims.UserID, u.ID.String())
	}
	if claims.DeviceID != "" {
		t.Errorf("JWT device_id = %q, want 空（用户会话不得伪装设备凭证）", claims.DeviceID)
	}
	if len(claims.Roles) != 1 || claims.Roles[0] != "operator" {
		t.Errorf("JWT roles = %v, want [operator]（角色必须来自库，而非硬编码）", claims.Roles)
	}
}

// 用户不存在与密码错误必须返回逐字节相同的响应：否则 401 的差异会变成
// 用户名枚举通道。
func TestEdgeLogin_WrongPasswordAndUnknownUserShareMessage(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	seedEdgeUser(t, client, "op-known", "secret123", "operator")

	wrongPwd := postEdgeLogin(t, srv, `{"username":"op-known","password":"bad-password"}`)
	unknown := postEdgeLogin(t, srv, `{"username":"op-nobody","password":"secret123"}`)

	for name, w := range map[string]*httptest.ResponseRecorder{
		"密码错误":  wrongPwd,
		"用户不存在": unknown,
	} {
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s status = %d, want 401; body=%s", name, w.Code, w.Body.String())
		}
	}

	if wrongPwd.Body.String() != unknown.Body.String() {
		t.Errorf("两种失败的响应不一致，存在用户名枚举风险：\n密码错误: %s\n用户不存在: %s",
			wrongPwd.Body.String(), unknown.Body.String())
	}
}

// is_active=false 的账号必须拒绝登录，且返回与设计一致的 401/20004。
func TestEdgeLogin_InactiveUserRejected(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "op-inactive", "secret123", "operator")

	if err := client.User.UpdateOneID(u.ID).SetIsActive(false).Exec(context.Background()); err != nil {
		t.Fatalf("停用用户失败: %v", err)
	}

	w := postEdgeLogin(t, srv, `{"username":"op-inactive","password":"secret123"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", w.Code, w.Body.String())
	}

	var resp edgeLoginResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是预期 JSON: %v; body=%s", err, w.Body.String())
	}
	if resp.Code != 20004 {
		t.Errorf("code = %d, want 20004", resp.Code)
	}
	if !strings.Contains(resp.Message, "停用") {
		t.Errorf("message = %q, want 包含『停用』", resp.Message)
	}
	if resp.Data.Token != "" {
		t.Error("停用账号不得拿到 token")
	}
}

func TestEdgeLogin_MissingFields(t *testing.T) {
	srv, _ := newEdgeLoginTestServer(t)

	cases := []struct {
		name string
		body string
	}{
		{"缺用户名", `{"password":"secret123"}`},
		{"缺密码", `{"username":"op-line1"}`},
		{"空对象", `{}`},
		{"非法 JSON", `{"username":`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := postEdgeLogin(t, srv, tc.body)
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400; body=%s", w.Code, w.Body.String())
			}

			var resp edgeLoginResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("响应不是预期 JSON: %v; body=%s", err, w.Body.String())
			}
			if resp.Code != 10001 {
				t.Errorf("code = %d, want 10001", resp.Code)
			}
		})
	}
}

// 旧的硬编码测试账号必须失效 —— 这是本次需求本身，用用例锁死。
func TestEdgeLogin_HardcodedAccountRemoved(t *testing.T) {
	srv, _ := newEdgeLoginTestServer(t)

	for _, body := range []string{
		`{"username":"edge","password":"edge123"}`,
		`{"username":"edge","password":"edge"}`,
	} {
		w := postEdgeLogin(t, srv, body)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s status = %d, want 401（硬编码账号必须失效）; body=%s",
				body, w.Code, w.Body.String())
		}
	}
}

// 密码哈希必须与中心一致：两端建号都经 service.UserService 生成 bcrypt。
//
// bcrypt 自带随机盐，同一密码两次哈希不同，因此只能断言「算法一致」，
// 不能再像 SHA-256 时代那样比对固定字节值（NFR-011）。
func TestEdgeLogin_PasswordHashMatchesCenter(t *testing.T) {
	srv, client := newEdgeLoginTestServer(t)
	u := seedEdgeUser(t, client, "op-hash", "admin123", "operator")

	if !strings.HasPrefix(u.PasswordHash, "$2") {
		t.Fatalf("password_hash = %q, want $2 前缀（bcrypt，与中心同一实现）", u.PasswordHash)
	}

	w := postEdgeLogin(t, srv, `{"username":"op-hash","password":"admin123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("用 admin123 登录失败: status=%d body=%s", w.Code, w.Body.String())
	}
}
