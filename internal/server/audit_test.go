package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/auditlog"
	"github.com/yourusername/igh-silkroad/internal/database/ent/user"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// newAuditRouter 用生产构造函数装配路由，并返回 seed 出来的 admin 身份。
func newAuditRouter(t *testing.T) (*gin.Engine, *ent.Client, *CenterServer, string, string) {
	t.Helper()

	client := newServerTestClient(t)
	srv := newCenterServerForTest(t, client)
	adminID := seedTestUser(t, client, "alice", "admin", true)

	token, err := srv.jwtAuth.GenerateToken(adminID, "alice", []string{"admin"})
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	return srv.router, client, srv, adminID, token
}

func postJSON(t *testing.T, router *gin.Engine, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "audit-test-agent")
	router.ServeHTTP(w, req)
	return w
}

func auditRowsByAction(t *testing.T, client *ent.Client, action string) []*ent.AuditLog {
	t.Helper()
	rows, err := client.AuditLog.Query().Where(auditlog.ActionEQ(action)).All(context.Background())
	if err != nil {
		t.Fatalf("查询审计失败: %v", err)
	}
	return rows
}

// 验收 2：admin 成功创建用户必须落一条真实审计，操作者与 token 一致。
func TestAudit_AdminCreateUserRecorded(t *testing.T) {
	router, client, _, adminID, token := newAuditRouter(t)

	w := postJSON(t, router, "/v1/users", token,
		`{"username":"bob","password":"secret123","real_name":"Bob","role":"viewer"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("创建用户失败: %d; body=%s", w.Code, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "user.create")
	if len(rows) != 1 {
		t.Fatalf("user.create 审计 %d 条, want 1", len(rows))
	}
	row := rows[0]
	if row.Result != "success" || row.StatusCode != 200 {
		t.Errorf("result/status = %s/%d, want success/200", row.Result, row.StatusCode)
	}
	if row.ActorID == uuid.Nil || row.ActorID.String() != adminID {
		t.Errorf("actor_id = %v, want %s（必须与 token 的 user_id 一致）", row.ActorID, adminID)
	}
	if row.ActorUsername != "alice" || row.ActorRole != "admin" {
		t.Errorf("操作者 = %s/%s, want alice/admin", row.ActorUsername, row.ActorRole)
	}
	if row.Method != http.MethodPost || row.Route != "/v1/users" {
		t.Errorf("method/route = %s/%s, want POST /v1/users", row.Method, row.Route)
	}
	// 创建类操作不读响应体，resource_id 留空是本批的已知精度上限
	if row.ResourceID != "" {
		t.Errorf("resource_id = %q, want 空（创建类操作不得臆造 ID）", row.ResourceID)
	}
}

// 验收 2：viewer 被 403 拒绝也必须落库，且状态码保留真实值。
func TestAudit_RoleDeniedRecorded(t *testing.T) {
	router, client, srv, _, _ := newAuditRouter(t)

	viewerID := seedTestUser(t, client, "vera", "viewer", true)
	viewerToken, err := srv.jwtAuth.GenerateToken(viewerID, "vera", []string{"viewer"})
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}

	w := postJSON(t, router, "/v1/users", viewerToken,
		`{"username":"mallory","password":"secret123","real_name":"M","role":"admin"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer 创建用户 → %d, want 403; body=%s", w.Code, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "user.create")
	if len(rows) != 1 {
		t.Fatalf("被拒绝的请求也必须落库，实际 user.create 审计 %d 条", len(rows))
	}
	row := rows[0]
	if row.Result != "failed" || row.StatusCode != http.StatusForbidden {
		t.Errorf("result/status = %s/%d, want failed/403", row.Result, row.StatusCode)
	}
	if row.ActorID == uuid.Nil || row.ActorID.String() != viewerID {
		t.Errorf("actor_id = %v, want %s", row.ActorID, viewerID)
	}
	if row.ActorRole != "viewer" {
		t.Errorf("actor_role = %q, want viewer", row.ActorRole)
	}

	// 403 必须真的挡住业务：不能出现「先创建成功再报 403」
	exists, err := client.User.Query().Where(user.UsernameEQ("mallory")).Exist(context.Background())
	if err != nil {
		t.Fatalf("查询用户失败: %v", err)
	}
	if exists {
		t.Error("403 请求仍然创建了用户")
	}
}

// 设备凭证越权（requireUserPrincipal 拒绝）同样必须被记录。
func TestAudit_DevicePrincipalDeniedRecorded(t *testing.T) {
	router, client, srv, _, _ := newAuditRouter(t)

	deviceToken, err := srv.jwtAuth.GenerateEdgeToken("edge-dev")
	if err != nil {
		t.Fatalf("GenerateEdgeToken failed: %v", err)
	}

	w := postJSON(t, router, "/v1/edges/edge-dev/token", deviceToken, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("设备凭证签发 token → %d, want 403; body=%s", w.Code, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "edge.token_issue")
	if len(rows) != 1 {
		t.Fatalf("edge.token_issue 审计 %d 条, want 1", len(rows))
	}
	row := rows[0]
	if row.Result != "failed" || row.StatusCode != http.StatusForbidden {
		t.Errorf("result/status = %s/%d, want failed/403", row.Result, row.StatusCode)
	}
	if row.ResourceID != "edge-dev" {
		t.Errorf("resource_id = %q, want edge-dev（取路径参数 :code）", row.ResourceID)
	}
	// 设备凭证的 UserID 是 "edge-dev"，不是合法 UUID → actor_id 必须为空
	if row.ActorID != uuid.Nil {
		t.Errorf("actor_id = %v, want 空", row.ActorID)
	}
}

// 验收 3：登录成功与失败各一条；失败记录清洗后的用户名与原因码；
// 整表所有文本列不得出现密码明文。
func TestAudit_LoginSuccessAndFailureRecordedWithoutPassword(t *testing.T) {
	client := newServerTestClient(t)
	srv := newCenterServerForTest(t, client)

	const username, password = "alice", "secret123"
	created, err := srv.userService.CreateUser(context.Background(), "admin", &service.CreateUserRequest{
		Username: username,
		Password: password,
		RealName: "Alice",
		Role:     "admin",
	})
	if err != nil {
		t.Fatalf("seed user failed: %v", err)
	}

	login := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.router.ServeHTTP(w, req)
		return w
	}

	if w := login(`{"username":"alice","password":"secret123"}`); w.Code != http.StatusOK {
		t.Fatalf("正确密码登录失败: %d; body=%s", w.Code, w.Body.String())
	}
	// 用户名里带换行/制表符：入库前必须被清洗，否则日志可被注入伪造行
	if w := login("{\"username\":\"al\\tice\\r\\n\",\"password\":\"wrong-pass\"}"); w.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码登录 → %d, want 401; body=%s", w.Code, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "user.login")
	if len(rows) != 2 {
		t.Fatalf("登录审计 %d 条, want 2（成功/失败各一条）", len(rows))
	}

	var success, failure *ent.AuditLog
	for _, r := range rows {
		if r.Result == "success" {
			success = r
		} else if r.Result == "failed" {
			failure = r
		}
	}
	if success == nil || failure == nil {
		t.Fatalf("缺少成功或失败记录: %+v", rows)
	}

	if success.ActorID == uuid.Nil || success.ActorID.String() != created.ID {
		t.Errorf("成功登录 actor_id = %v, want %s", success.ActorID, created.ID)
	}
	if success.ActorUsername != "alice" || success.ActorRole != "admin" {
		t.Errorf("成功登录操作者 = %s/%s, want alice/admin", success.ActorUsername, success.ActorRole)
	}
	if success.Route != "/v1/login" || success.Method != http.MethodPost || success.StatusCode != 200 {
		t.Errorf("成功登录 method/route/status = %s/%s/%d", success.Method, success.Route, success.StatusCode)
	}

	if failure.StatusCode != http.StatusUnauthorized {
		t.Errorf("失败登录 status = %d, want 401", failure.StatusCode)
	}
	if failure.ActorID != uuid.Nil {
		t.Errorf("失败登录 actor_id = %v, want 空（无可信身份）", failure.ActorID)
	}
	// "al\tice\r\n" → 清洗为 "alice"
	if failure.ActorUsername != "alice" {
		t.Errorf("失败登录 actor_username = %q, want alice（去控制字符并 trim）", failure.ActorUsername)
	}
	if strings.ContainsAny(failure.ActorUsername, "\r\n\t") {
		t.Errorf("actor_username 未清洗: %q", failure.ActorUsername)
	}
	if failure.Detail["reason"] != "bad_credentials" {
		t.Errorf("失败原因 = %v, want bad_credentials", failure.Detail["reason"])
	}

	// 整表文本列 + JSON 明细的 LIKE 式扫描
	assertPasswordAbsent(t, client, password)
}

// 畸形请求体也必须落一条 malformed 记录。
func TestAudit_LoginMalformedRecorded(t *testing.T) {
	_, client, srv, _, _ := newAuditRouter(t)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/login", strings.NewReader(`{"username":"x\r\ny","password":`))
	req.Header.Set("Content-Type", "application/json")
	srv.router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("畸形请求体 → %d, want 400; body=%s", w.Code, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "user.login")
	if len(rows) != 1 {
		t.Fatalf("user.login 审计 %d 条, want 1", len(rows))
	}
	row := rows[0]
	if row.Result != "failed" || row.StatusCode != 400 || row.Detail["reason"] != "malformed" {
		t.Errorf("畸形登录记录 = %s/%d/%v, want failed/400/malformed",
			row.Result, row.StatusCode, row.Detail["reason"])
	}
	// ShouldBindJSON 可能在报错前填了 username；无论填没填，都不能带控制字符。
	if strings.ContainsAny(row.ActorUsername, "\r\n\t") {
		t.Errorf("actor_username 未清洗: %q", row.ActorUsername)
	}
}

// 超长用户名必须按 schema 的 50 字节上限截断，且不能切坏 UTF-8。
func TestAudit_UsernameTruncatedToSchemaLimit(t *testing.T) {
	_, client, srv, _, _ := newAuditRouter(t)

	longName := strings.Repeat("测", 40) // 120 字节
	body := `{"username":"` + longName + `","password":"wrong-pass"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	srv.router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("登录 → %d, want 401; body=%s", w.Code, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "user.login")
	if len(rows) != 1 {
		t.Fatalf("user.login 审计 %d 条, want 1", len(rows))
	}
	got := rows[0].ActorUsername
	if len(got) > 50 {
		t.Errorf("actor_username 长度 %d 字节, want <= 50", len(got))
	}
	if !strings.HasPrefix(longName, got) || got == "" {
		t.Errorf("截断结果不是原串前缀: %q", got)
	}
	if !isValidUTF8(got) {
		t.Errorf("截断切坏了 UTF-8: %q", got)
	}
}

// 验收 4：遍历活路由表，所有 /v1 写路由都必须有 action 映射。
// 新增写路由漏登记会立刻失败；排除清单只含设备上传/下发两条。
func TestAudit_AllWriteRoutesMapped(t *testing.T) {
	router, _, _, _, _ := newAuditRouter(t)

	excluded := map[string]struct{}{
		// 设备身份、高频，且 edge_events 已有逐条留痕
		"POST /v1/edges/:code/upload": {},
		// 只读端点（GET），列在这里只是为将来改成 POST 时显式提醒
		"POST /v1/edges/:code/base-data": {},
		// 设备身份：OTA 任务状态上报本身就是状态机的一次落库，
		// 表中已有完整的 updated_at + message，重复写审计只增噪声。
		"POST /v1/edges/:code/ota/tasks/:task/status": {},
	}

	writeMethods := map[string]struct{}{
		http.MethodPost: {}, http.MethodPut: {}, http.MethodPatch: {}, http.MethodDelete: {},
	}

	checked := 0
	for _, r := range router.Routes() {
		if !strings.HasPrefix(r.Path, "/v1") {
			continue
		}
		if _, ok := writeMethods[r.Method]; !ok {
			continue
		}
		key := r.Method + " " + r.Path
		if _, ok := excluded[key]; ok {
			continue
		}
		checked++
		if _, ok := lookupAuditRoute(r.Method, r.Path); !ok {
			t.Errorf("写路由 %s 未登记审计 action —— 新增写接口漏了映射，审计会出现盲区", key)
		}
	}

	if checked < 8 {
		t.Fatalf("只检查到 %d 条写路由，疑似遍历逻辑失效", checked)
	}

	// 反向证明断言不是空转：未登记的路由必须判为「无映射」
	if _, ok := lookupAuditRoute(http.MethodPost, "/v1/__audit_probe"); ok {
		t.Error("未登记的路由被判为已覆盖，覆盖检查是空转")
	}
	// 登录由 handleLogin 显式记录，也必须在映射表中占位，
	// 否则「遍历活路由」会把它当成遗漏（或反过来漏掉未记录的登录）。
	if _, ok := lookupAuditRoute(http.MethodPost, "/v1/login"); !ok {
		t.Error("POST /v1/login 未登记 action（登录需要在 handler 内显式记录）")
	}

	// 映射表里不得出现已删除的路由（反向漂移）。
	for key := range auditRouteActions {
		if key == "POST /v1/login" {
			continue
		}
		if !routeRegistered(router, key) {
			t.Errorf("审计映射 %q 对应的路由不存在（映射表与路由表漂移）", key)
		}
	}
}

// 验收 5：查询接口仅 admin；过滤生效；page_size 上限 200；结构为 PageSuccess。
func TestAudit_QueryEndpointPermissionsAndFilters(t *testing.T) {
	router, client, srv, adminID, adminToken := newAuditRouter(t)
	ctx := context.Background()

	viewerID := seedTestUser(t, client, "vera", "viewer", true)
	viewerToken, err := srv.jwtAuth.GenerateToken(viewerID, "vera", []string{"viewer"})
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}

	adminUUID, _ := uuid.Parse(adminID)
	seedAt := func(action, result string, status int) {
		_, err := srv.auditService.Record(ctx, &service.AuditEntry{
			ActorID:       &adminUUID,
			ActorUsername: "alice",
			ActorRole:     "admin",
			Action:        action,
			ResourceType:  "user",
			Method:        "POST",
			Route:         "/v1/users",
			StatusCode:    status,
			Result:        result,
			IP:            "127.0.0.1",
		})
		if err != nil {
			t.Fatalf("seed audit failed: %v", err)
		}
	}
	seedAt("user.create", "success", 200)
	seedAt("user.update", "success", 200)
	seedAt("user.delete", "failed", 403)

	get := func(path, token string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		router.ServeHTTP(w, req)
		return w
	}

	// viewer 必须 403，且 GET 本身不产生审计记录
	before, _ := client.AuditLog.Query().Count(ctx)
	if w := get("/v1/audit-logs", viewerToken); w.Code != http.StatusForbidden {
		t.Errorf("viewer 查询审计 → %d, want 403; body=%s", w.Code, w.Body.String())
	}
	after, _ := client.AuditLog.Query().Count(ctx)
	if after != before {
		t.Errorf("GET /v1/audit-logs 产生了审计记录（%d → %d）；审计查询自身不应被记录", before, after)
	}

	// admin + action 过滤
	w := get("/v1/audit-logs?action=user.create", adminToken)
	if w.Code != http.StatusOK {
		t.Fatalf("admin 查询审计 → %d; body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Code int `json:"code"`
		Data []struct {
			Action string `json:"action"`
		} `json:"data"`
		Pagination struct {
			Page     int `json:"page"`
			PageSize int `json:"page_size"`
			Total    int `json:"total"`
		} `json:"pagination"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是 PageSuccess JSON: %v; body=%s", err, w.Body.String())
	}
	if resp.Pagination.Total != 1 || len(resp.Data) != 1 || resp.Data[0].Action != "user.create" {
		t.Errorf("action 过滤结果不符: %+v", resp)
	}

	// from/to 过滤：全部落在 [now-1h, now+1h] 内
	q := url.Values{}
	q.Set("from", time.Now().Add(time.Hour).Format(time.RFC3339)) // 未来起点 → 0 条
	if w := get("/v1/audit-logs?"+q.Encode(), adminToken); w.Code != http.StatusOK {
		t.Fatalf("from 过滤请求失败: %d", w.Code)
	} else {
		var r2 struct {
			Pagination struct {
				Total int `json:"total"`
			} `json:"pagination"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &r2)
		if r2.Pagination.Total != 0 {
			t.Errorf("未来 from 的 total = %d, want 0", r2.Pagination.Total)
		}
	}

	q = url.Values{}
	q.Set("from", time.Now().Add(-time.Hour).Format(time.RFC3339))
	q.Set("to", time.Now().Add(time.Hour).Format(time.RFC3339))
	if w := get("/v1/audit-logs?"+q.Encode(), adminToken); w.Code != http.StatusOK {
		t.Fatalf("from/to 过滤请求失败: %d", w.Code)
	} else {
		var r2 struct {
			Pagination struct {
				Total int `json:"total"`
			} `json:"pagination"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &r2)
		if r2.Pagination.Total != 3 {
			t.Errorf("时间窗口内 total = %d, want 3", r2.Pagination.Total)
		}
	}

	// page_size=1000 必须被 api.ParsePagination 截到 200
	if w := get("/v1/audit-logs?page_size=1000", adminToken); w.Code != http.StatusOK {
		t.Fatalf("大 page_size 请求失败: %d", w.Code)
	} else {
		var r2 struct {
			Pagination struct {
				PageSize int `json:"page_size"`
			} `json:"pagination"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &r2)
		if r2.Pagination.PageSize != 200 {
			t.Errorf("page_size = %d, want 200（上限裁剪）", r2.Pagination.PageSize)
		}
	}

	// 非法时间格式必须 400，而不是静默忽略过滤条件
	if w := get("/v1/audit-logs?from=yesterday", adminToken); w.Code != http.StatusBadRequest {
		t.Errorf("非法 from → %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

// 验收 7：审计库不可用时业务写接口仍成功（fail-open，只记日志）。
func TestAudit_FailOpenWhenAuditStoreUnavailable(t *testing.T) {
	router, client, srv, _, token := newAuditRouter(t)

	// 一个独立的、已关闭的库：审计写入必然失败，但业务库仍然健康。
	broken := newServerTestClient(t)
	broken.Close()
	srv.auditService = service.NewAuditService(broken)

	w := postJSON(t, router, "/v1/users", token,
		`{"username":"carol","password":"secret123","real_name":"Carol","role":"viewer"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("审计库故障时业务请求被拖垮: %d; body=%s", w.Code, w.Body.String())
	}

	exists, err := client.User.Query().Where(user.UsernameEQ("carol")).Exist(context.Background())
	if err != nil {
		t.Fatalf("查询用户失败: %v", err)
	}
	if !exists {
		t.Error("业务写入未生效（审计失败不应回滚业务）")
	}
}

// 停用账号（requireActiveUser 拒绝）同样必须留痕。
func TestAudit_InactiveAccountDeniedRecorded(t *testing.T) {
	router, client, srv, _, _ := newAuditRouter(t)

	inactiveID := seedTestUser(t, client, "ivy", "admin", false)
	token, err := srv.jwtAuth.GenerateToken(inactiveID, "ivy", []string{"admin"})
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}

	w := postJSON(t, router, "/v1/users", token,
		`{"username":"nobody","password":"secret123","real_name":"N","role":"viewer"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("停用账号 → %d, want 403; body=%s", w.Code, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "user.create")
	if len(rows) != 1 {
		t.Fatalf("停用账号的拒绝未被记录：user.create 审计 %d 条", len(rows))
	}
	if rows[0].Result != "failed" || rows[0].StatusCode != http.StatusForbidden {
		t.Errorf("result/status = %s/%d, want failed/403", rows[0].Result, rows[0].StatusCode)
	}
	if rows[0].ActorID == uuid.Nil || rows[0].ActorID.String() != inactiveID {
		t.Errorf("actor_id = %v, want %s（凭 claim 记录被拒操作者）", rows[0].ActorID, inactiveID)
	}
}

// 排除清单内的端点不得产生审计噪声：设备上传与全部 GET 都不记录。
func TestAudit_ExcludedRoutesProduceNoNoise(t *testing.T) {
	router, client, srv, _, _ := newAuditRouter(t)
	ctx := context.Background()

	deviceToken, err := srv.jwtAuth.GenerateEdgeToken("edge-unknown")
	if err != nil {
		t.Fatalf("GenerateEdgeToken failed: %v", err)
	}

	// 设备上传：未注册设备被拒（403），但不得留下审计记录
	w := postJSON(t, router, "/v1/edges/edge-unknown/upload", deviceToken, `{}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("未注册设备上传 → %d, want 403", w.Code)
	}

	// GET 不记录
	for _, path := range []string{"/v1/lots", "/v1/edges/edge-unknown/base-data"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+deviceToken)
		router.ServeHTTP(w, req)
	}

	count, err := client.AuditLog.Query().Count(ctx)
	if err != nil {
		t.Fatalf("查询审计失败: %v", err)
	}
	if count != 0 {
		rows, _ := client.AuditLog.Query().All(ctx)
		t.Fatalf("排除路由产生了 %d 条审计记录: %+v", count, rows)
	}
}

// 签发设备 token 必须留痕，但 token 值本身绝不入表。
func TestAudit_EdgeTokenIssueRecordedWithoutTokenValue(t *testing.T) {
	router, client, _, adminID, token := newAuditRouter(t)

	w := postJSON(t, router, "/v1/edges", token,
		`{"edge_code":"edge-9","edge_name":"E9","ip_address":"127.0.0.1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("注册设备失败: %d; body=%s", w.Code, w.Body.String())
	}

	w = postJSON(t, router, "/v1/edges/edge-9/token", token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("签发设备凭证失败: %d; body=%s", w.Code, w.Body.String())
	}

	var issued struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &issued); err != nil || issued.Data.Token == "" {
		t.Fatalf("响应缺少 token: %v; body=%s", err, w.Body.String())
	}

	rows := auditRowsByAction(t, client, "edge.token_issue")
	if len(rows) != 1 {
		t.Fatalf("edge.token_issue 审计 %d 条, want 1", len(rows))
	}
	row := rows[0]
	if row.Result != "success" || row.ResourceID != "edge-9" {
		t.Errorf("result/resource_id = %s/%q, want success/edge-9", row.Result, row.ResourceID)
	}
	if row.ActorID == uuid.Nil || row.ActorID.String() != adminID {
		t.Errorf("actor_id = %v, want %s", row.ActorID, adminID)
	}

	// 中间件不读响应体，签发出的 token 在物理上不可能入表 —— 这里做终态断言。
	assertTextAbsent(t, client, issued.Data.Token, "签发 token")
}

// 保留期配置读取：非法/非正值必须回退默认值，而不是禁用清理。
func TestAuditRetentionFromEnv(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"默认", "", 90 * 24 * time.Hour},
		{"正常", "7", 7 * 24 * time.Hour},
		{"零", "0", 90 * 24 * time.Hour},
		{"负数", "-3", 90 * 24 * time.Hour},
		{"非数字", "abc", 90 * 24 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUDIT_RETENTION_DAYS", tc.raw)
			if got := AuditRetentionFromEnv(); got != tc.want {
				t.Errorf("AUDIT_RETENTION_DAYS=%q → %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

// ---------- 测试辅助 ----------

// assertPasswordAbsent 扫描整表所有文本列与 JSON 明细，断言密码明文零次出现。
//
// 这是验收 3 的核心：中间件不读请求体，密码只可能在登录时经用户名/UA 泄漏，
// 因此逐列拼接后做子串扫描，比只看某几个字段更严。
func assertPasswordAbsent(t *testing.T, client *ent.Client, password string) {
	t.Helper()
	assertTextAbsent(t, client, password, "密码")
}

// assertTextAbsent 对整表所有文本列与 JSON 明细做子串扫描。
func assertTextAbsent(t *testing.T, client *ent.Client, needle, what string) {
	t.Helper()
	if needle == "" {
		t.Fatalf("%s 为空，断言无意义", what)
	}

	rows, err := client.AuditLog.Query().All(context.Background())
	if err != nil {
		t.Fatalf("查询审计失败: %v", err)
	}

	for _, row := range rows {
		detail, _ := json.Marshal(row.Detail)
		text := strings.Join([]string{
			row.ActorUsername,
			row.ActorRole,
			row.Action,
			row.ResourceType,
			row.ResourceID,
			row.Method,
			row.Route,
			row.Result,
			row.IP,
			row.UserAgent,
			string(detail),
		}, "\x00")

		if strings.Contains(text, needle) {
			t.Fatalf("%s 出现在审计记录 %s 中: %q", what, row.ID, text)
		}
	}
}

func isValidUTF8(s string) bool { return utf8.ValidString(s) }
