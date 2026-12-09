package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// newEdgeLoginIPTestServer 构造带登录 IP 白名单的边端服务器。
//
// 直接走生产构造函数：白名单是启动参数，必须验证它真的被装进了
// handler 链路，而不是只测一个独立的匹配函数。
func newEdgeLoginIPTestServer(t *testing.T, cidrs ...string) *EdgeServer {
	t.Helper()

	gin.SetMode(gin.TestMode)
	client := newServerTestClient(t)

	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		prefixes = append(prefixes, netip.MustParsePrefix(raw))
	}
	return NewEdgeServer(client, "edge-001", "http://center.invalid", "test-secret", "", 0, prefixes...)
}

// postEdgeLoginFrom 从指定直连地址发起登录请求。
//
// RemoteAddr 故意不带任何 X-Forwarded-For：白名单只认直连地址，
// 这里模拟的正是「客户端/最后一跳直接连到边端」的真实形态。
func postEdgeLoginFrom(t *testing.T, srv *EdgeServer, remoteAddr, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/v1/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)
	return w
}

// 命中白名单的 IPv4 来源正常登录。
func TestEdgeLoginIP_AllowedIPv4(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t, "10.0.0.0/8")
	seedEdgeUser(t, srv.client, "op-line1", "secret123", "operator")

	w := postEdgeLoginFrom(t, srv, "10.1.2.3:5555", `{"username":"op-line1","password":"secret123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

// 命中白名单的 IPv6 来源正常登录（RemoteAddr 形如 [addr]:port）。
func TestEdgeLoginIP_AllowedIPv6(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t, "2001:db8::/32")
	seedEdgeUser(t, srv.client, "op-line1", "secret123", "operator")

	w := postEdgeLoginFrom(t, srv, "[2001:db8::5]:12345", `{"username":"op-line1","password":"secret123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

// 未命中返回 403，且响应与账号是否存在无关 —— 否则 403 的差异本身
// 就成了用户名枚举通道。
func TestEdgeLoginIP_DeniedDoesNotLeakAccount(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t, "10.0.0.0/8")
	seedEdgeUser(t, srv.client, "op-known", "secret123", "operator")

	known := postEdgeLoginFrom(t, srv, "192.168.1.9:4000", `{"username":"op-known","password":"secret123"}`)
	unknown := postEdgeLoginFrom(t, srv, "192.168.1.9:4001", `{"username":"nobody","password":"whatever"}`)

	for name, w := range map[string]*httptest.ResponseRecorder{
		"已知账号": known,
		"未知账号": unknown,
	} {
		if w.Code != http.StatusForbidden {
			t.Errorf("%s status = %d, want 403; body=%s", name, w.Code, w.Body.String())
		}
	}

	if known.Body.String() != unknown.Body.String() {
		t.Errorf("被拒来源的响应因账号不同而不同，存在枚举风险：\n%s\n%s",
			known.Body.String(), unknown.Body.String())
	}
	if strings.Contains(known.Body.String(), "op-known") {
		t.Errorf("响应泄露了账号名: %s", known.Body.String())
	}

	var resp edgeLoginResponse
	if err := json.Unmarshal(known.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是预期 JSON: %v; body=%s", err, known.Body.String())
	}
	if resp.Data.Token != "" {
		t.Error("被拒来源不得拿到 token")
	}
}

// 伪造 X-Forwarded-For 不能绕过白名单：只信任直连地址。
func TestEdgeLoginIP_IgnoresForwardedFor(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t, "10.0.0.0/8")
	seedEdgeUser(t, srv.client, "op-line1", "secret123", "operator")

	req := httptest.NewRequest(http.MethodPost, "/v1/login",
		strings.NewReader(`{"username":"op-line1","password":"secret123"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.168.1.9:4000"
	req.Header.Set("X-Forwarded-For", "10.1.2.3")

	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（X-Forwarded-For 必须被忽略）; body=%s", w.Code, w.Body.String())
	}
}

// IPv4-mapped IPv6 直连地址应等价于其 IPv4 地址，否则双栈监听下
// 同一台机器会时而命中、时而落空。
func TestEdgeLoginIP_IPv4MappedIPv6(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t, "10.0.0.0/8")
	seedEdgeUser(t, srv.client, "op-line1", "secret123", "operator")

	w := postEdgeLoginFrom(t, srv, "[::ffff:10.1.2.3]:5555", `{"username":"op-line1","password":"secret123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

// 无法解析的 RemoteAddr 在启用白名单时必须 fail closed。
func TestEdgeLoginIP_UnparsableRemoteAddrDenied(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t, "10.0.0.0/8")

	w := postEdgeLoginFrom(t, srv, "not-an-address", `{"username":"op-line1","password":"secret123"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", w.Code, w.Body.String())
	}
}

// 未配置白名单（空列表）时放行任意来源：开发默认行为。
func TestEdgeLoginIP_NoAllowlistPermitsAny(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t)
	seedEdgeUser(t, srv.client, "op-line1", "secret123", "operator")

	w := postEdgeLoginFrom(t, srv, "203.0.113.77:4444", `{"username":"op-line1","password":"secret123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（空列表不限制）; body=%s", w.Code, w.Body.String())
	}
}

// 运行期替换白名单必须立即生效（NFR-073 配置热更新）：
// 先被拒绝的来源，加入白名单后可以登录；移出后再次被拒绝。
func TestEdgeLoginIP_HotReloadAllowlist(t *testing.T) {
	srv := newEdgeLoginIPTestServer(t) // 启动时不限制
	seedEdgeUser(t, srv.client, "op-line1", "secret123", "operator")

	body := `{"username":"op-line1","password":"secret123"}`

	// 收紧为只允许 10/8。
	srv.SetLoginAllowedPrefixes([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
	if w := postEdgeLoginFrom(t, srv, "203.0.113.9:1234", body); w.Code != http.StatusForbidden {
		t.Fatalf("收紧后外部来源 status = %d, want 403", w.Code)
	}
	if w := postEdgeLoginFrom(t, srv, "10.1.2.3:1234", body); w.Code != http.StatusOK {
		t.Fatalf("白名单内来源 status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	// 再次放宽：外部来源恢复可用。
	srv.SetLoginAllowedPrefixes(nil)
	if w := postEdgeLoginFrom(t, srv, "203.0.113.9:1234", body); w.Code != http.StatusOK {
		t.Fatalf("放宽后 status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}
