package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/yourusername/igh-silkroad/internal/sync/models"
)

// 等级字典的三条管理路由必须注册，且只对 admin 开放。
//
// 用生产路由（newRealRouterWithRole）验证：把路由挂到 authorized 组内却漏掉
// requireRole("admin") 时，任何登录角色都能改全厂共用的等级字典，并经由
// base-data 下发到每一台边端 —— 这正是本任务要收口的写入口。
func TestRealRouter_GradeDefinitionRoutesAreAdminOnly(t *testing.T) {
	const (
		listPath = "/v1/grade-definitions"
		itemPath = "/v1/grade-definitions/00000000-0000-0000-0000-000000000001"
		body     = `{"grade_type":"sorting","grade_code":"ROLE-TEST","grade_name":"权限测试"}`
	)

	// 存在性：删掉注册行时，「非 403」会被 404 混过去
	adminRouter, adminToken := newRealRouterWithRole(t, "admin")
	for _, want := range []string{
		"GET " + listPath,
		"POST " + listPath,
		"PUT /v1/grade-definitions/:id",
	} {
		if !routeRegistered(adminRouter, want) {
			t.Errorf("生产路由缺少 %s", want)
		}
	}

	cases := []struct{ method, path, body string }{
		{http.MethodGet, listPath, ""},
		{http.MethodPost, listPath, body},
		{http.MethodPut, itemPath, `{"is_active":false}`},
	}

	for _, role := range []string{"viewer", "operator", "inspector"} {
		t.Run(role, func(t *testing.T) {
			router, token := newRealRouterWithRole(t, role)

			for _, tc := range cases {
				t.Run(tc.method+" "+tc.path, func(t *testing.T) {
					w := httptest.NewRecorder()
					req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
					req.Header.Set("Authorization", "Bearer "+token)
					if tc.body != "" {
						req.Header.Set("Content-Type", "application/json")
					}
					router.ServeHTTP(w, req)

					if w.Code != http.StatusForbidden {
						t.Errorf("%s 访问 %s %s → %d，期望 403; body=%s",
							role, tc.method, tc.path, w.Code, w.Body.String())
					}
				})
			}
		})
	}

	t.Run("设备凭证", func(t *testing.T) {
		router, deviceToken, _ := newRealRouter(t)
		for _, tc := range cases {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+deviceToken)
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			router.ServeHTTP(w, req)

			if w.Code != http.StatusForbidden {
				t.Errorf("设备凭证访问 %s %s → %d，期望 403; body=%s",
					tc.method, tc.path, w.Code, w.Body.String())
			}
		}
	})

	// admin 必须真的抵达 handler：路由挂错组、或 handler 未接线时这里会红。
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, listPath, nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	adminRouter.ServeHTTP(w, req)
	if w.Code == http.StatusForbidden || w.Code == http.StatusNotFound {
		t.Errorf("admin 访问 GET %s → %d，期望抵达 handler; body=%s", listPath, w.Code, w.Body.String())
	}
}

// admin 的完整闭环：创建 → 查询可见 → 停用（不做 DELETE）→ 过滤结果变化，
// 且重复创建映射为 409。使用真实 client，断言的是生产路由 + 服务 + 数据库。
func TestRealRouter_AdminManagesGradeDefinitions(t *testing.T) {
	router, token := newRealRouterWithRole(t, "admin")

	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		router.ServeHTTP(w, req)
		return w
	}

	const createBody = `{"grade_type":"sorting","grade_code":"ADMIN-1","grade_name":"管理员一级","sort_order":1}`

	w := call(http.MethodPost, "/v1/grade-definitions", createBody)
	if w.Code != http.StatusOK {
		t.Fatalf("创建 status = %d; body=%s", w.Code, w.Body.String())
	}

	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应失败: %v", err)
	}
	if _, err := uuid.Parse(created.Data.ID); err != nil {
		t.Fatalf("创建响应 id 非法: %q", created.Data.ID)
	}

	// 重复创建：409 + 40003
	dup := call(http.MethodPost, "/v1/grade-definitions", createBody)
	if dup.Code != http.StatusConflict {
		t.Errorf("重复创建 status = %d，期望 409; body=%s", dup.Code, dup.Body.String())
	}

	// 停用（不做 DELETE）
	if w := call(http.MethodPut, "/v1/grade-definitions/"+created.Data.ID, `{"is_active":false}`); w.Code != http.StatusOK {
		t.Fatalf("停用 status = %d; body=%s", w.Code, w.Body.String())
	}

	listContains := func(query, id string) bool {
		t.Helper()
		w := call(http.MethodGet, "/v1/grade-definitions"+query, "")
		if w.Code != http.StatusOK {
			t.Fatalf("查询 status = %d; body=%s", w.Code, w.Body.String())
		}
		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析列表失败: %v", err)
		}
		for _, row := range resp.Data {
			if row.ID == id {
				return true
			}
		}
		return false
	}

	if !listContains("?is_active=false&grade_type=sorting", created.Data.ID) {
		t.Error("停用后的等级定义未出现在 is_active=false 列表中")
	}
	if listContains("?is_active=true&grade_type=sorting", created.Data.ID) {
		t.Error("停用后的等级定义仍出现在 is_active=true 列表中")
	}
}

// 停用后 Center 下发给边端的 grades 不再包含该条 —— 这是字典管理 API 的闭环
// 目的：过去字典只能靠 seed 与同步下发，停用没有入口。
//
// 走真实路由与服务，最后用 BaseDataProvider 拉取，断言的是「管理 API →
// provider 过滤」这条链路，而不是 provider 单测。
func TestRealRouter_DeactivatedGradeNotBroadcast(t *testing.T) {
	client := newServerTestClient(t)
	srv := newCenterServerForTest(t, client)

	adminID := seedTestUser(t, client, "gd-admin", "admin", true)
	token, err := srv.jwtAuth.GenerateToken(adminID, "gd-admin", []string{"admin"})
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}

	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/grade-definitions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		srv.router.ServeHTTP(w, req)
		return w
	}

	const body = `{"grade_type":"vision","grade_code":"BC-1","grade_name":"下发回归"}`
	w := post(body)
	if w.Code != http.StatusOK {
		t.Fatalf("创建 status = %d; body=%s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应失败: %v", err)
	}

	pullCodes := func() map[string]bool {
		t.Helper()
		// grades 是全厂共享配置，provider 不按设备过滤，故 EdgeID 可用任意值。
		resp, err := srv.dataProvider.HandlePullRequest(context.Background(), &models.BaseDataPullRequest{
			EdgeID: "edge-any",
			Tables: []string{"grades"},
		})
		if err != nil {
			t.Fatalf("HandlePullRequest: %v", err)
		}
		out := make(map[string]bool)
		for _, row := range resp.Data["grades"] {
			code, _ := row["grade_code"].(string)
			out[code] = true
		}
		return out
	}

	if !pullCodes()["BC-1"] {
		t.Fatal("启用状态下 provider 未下发该等级")
	}

	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/v1/grade-definitions/"+created.Data.ID,
		strings.NewReader(`{"is_active":false}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	srv.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("停用 status = %d; body=%s", w.Code, w.Body.String())
	}

	if pullCodes()["BC-1"] {
		t.Error("停用后 provider 仍下发该等级：Edge 会继续按已停用字典落地")
	}

	// 顺带确认行还在（不是 DELETE），只是 is_active=false
	id, _ := uuid.Parse(created.Data.ID)
	row, err := client.Grade.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("停用不应删除行: %v", err)
	}
	if row.IsActive {
		t.Error("is_active 仍为 true")
	}
}
