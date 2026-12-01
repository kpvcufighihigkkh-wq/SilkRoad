package v1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	centerv1 "github.com/yourusername/igh-silkroad/api/center/v1"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/grade"
	"github.com/yourusername/igh-silkroad/internal/service"
)

// setupGradeDefinitionRouter 用最小路由装配等级字典 handler。
// 权限（仅 admin）由 internal/server 的生产路由测试覆盖，这里只钉
// 「参数 → 服务 → HTTP 状态码/错误码」的映射。
func setupGradeDefinitionRouter(t *testing.T) (*gin.Engine, *service.GradeDictionaryService, *ent.Client) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	client := setupTestClientShared(t)
	svc := service.NewGradeDictionaryService(client)
	h := centerv1.NewGradeDictionaryHandler(svc)

	router := gin.New()
	router.GET("/v1/grade-definitions", h.ListGradeDefinitions)
	router.POST("/v1/grade-definitions", h.CreateGradeDefinition)
	router.PUT("/v1/grade-definitions/:id", h.UpdateGradeDefinition)

	return router, svc, client
}

// gdBoolPtr 生成 *bool（本包内无同名 helper，独立命名避免与其它测试文件冲突）。
func gdBoolPtr(b bool) *bool { return &b }

func doJSON(t *testing.T, router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	return w
}

func decodeErrorCode(t *testing.T, w *httptest.ResponseRecorder) int {
	t.Helper()
	var resp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析错误响应失败: %v; body=%s", err, w.Body.String())
	}
	return resp.Code
}

func TestGradeDefinitionHandler_CreateOK(t *testing.T) {
	router, _, client := setupGradeDefinitionRouter(t)
	ctx := context.Background()

	w := doJSON(t, router, http.MethodPost, "/v1/grade-definitions",
		`{"grade_type":"sorting","grade_code":"A","grade_name":"一级","description":"desc","sort_order":3}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200; body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		Code int `json:"code"`
		Data struct {
			ID        string `json:"id"`
			GradeType string `json:"grade_type"`
			GradeCode string `json:"grade_code"`
			IsActive  bool   `json:"is_active"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp.Code != 0 || resp.Data.ID == "" {
		t.Fatalf("响应不符: %s", w.Body.String())
	}
	if resp.Data.GradeType != "sorting" || resp.Data.GradeCode != "A" || !resp.Data.IsActive {
		t.Errorf("响应数据不符: %+v", resp.Data)
	}

	id, err := uuid.Parse(resp.Data.ID)
	if err != nil {
		t.Fatalf("id 不是 UUID: %v", err)
	}
	if ok, err := client.Grade.Query().Where(grade.IDEQ(id)).Exist(ctx); err != nil || !ok {
		t.Errorf("等级定义未落库: exists=%v err=%v", ok, err)
	}
}

// 重复 (grade_type, grade_code) 由唯一索引拒绝，handler 必须映射 409 + 40003，
// 而不是 500 —— 否则运维无法区分「客户端重复提交」与「Center 故障」。
func TestGradeDefinitionHandler_CreateDuplicate409(t *testing.T) {
	router, _, _ := setupGradeDefinitionRouter(t)

	body := `{"grade_type":"sorting","grade_code":"DUP","grade_name":"重复"}`
	if w := doJSON(t, router, http.MethodPost, "/v1/grade-definitions", body); w.Code != http.StatusOK {
		t.Fatalf("首次创建 status = %d; body=%s", w.Code, w.Body.String())
	}

	w := doJSON(t, router, http.MethodPost, "/v1/grade-definitions", body)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409; body=%s", w.Code, w.Body.String())
	}
	if code := decodeErrorCode(t, w); code != 40003 {
		t.Errorf("code = %d，期望 40003（api.CodeDataConflict）", code)
	}
}

func TestGradeDefinitionHandler_CreateInvalidEnum400(t *testing.T) {
	router, _, _ := setupGradeDefinitionRouter(t)

	w := doJSON(t, router, http.MethodPost, "/v1/grade-definitions",
		`{"grade_type":"unknown","grade_code":"A","grade_name":"一级"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d，期望 400; body=%s", w.Code, w.Body.String())
	}
	if code := decodeErrorCode(t, w); code != 10001 {
		t.Errorf("code = %d，期望 10001", code)
	}
}

func TestGradeDefinitionHandler_UpdateNotFound404(t *testing.T) {
	router, _, _ := setupGradeDefinitionRouter(t)

	w := doJSON(t, router, http.MethodPut, "/v1/grade-definitions/"+uuid.NewString(),
		`{"grade_name":"新名"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404; body=%s", w.Code, w.Body.String())
	}
	if code := decodeErrorCode(t, w); code != 40001 {
		t.Errorf("code = %d，期望 40001", code)
	}
}

func TestGradeDefinitionHandler_UpdateInvalidUUID400(t *testing.T) {
	router, _, _ := setupGradeDefinitionRouter(t)

	w := doJSON(t, router, http.MethodPut, "/v1/grade-definitions/not-a-uuid",
		`{"grade_name":"新名"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d，期望 400; body=%s", w.Code, w.Body.String())
	}
	if code := decodeErrorCode(t, w); code != 10001 {
		t.Errorf("code = %d，期望 10001", code)
	}
}

// 更新请求体里即便带了 grade_type / grade_code，也不得改动业务字符串引用。
// 不定义这两个字段是刻意的：整体回传实体的前端 PUT 不应把编码改坏，
// 也不应因此报错。
func TestGradeDefinitionHandler_UpdateIgnoresTypeAndCode(t *testing.T) {
	router, svc, client := setupGradeDefinitionRouter(t)
	ctx := context.Background()

	created, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "sorting", GradeCode: "KEEP", GradeName: "原名",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	w := doJSON(t, router, http.MethodPut, "/v1/grade-definitions/"+created.ID,
		`{"grade_name":"新名","grade_type":"vision","grade_code":"CHANGED"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200; body=%s", w.Code, w.Body.String())
	}

	id, _ := uuid.Parse(created.ID)
	row, err := client.Grade.Get(ctx, id)
	if err != nil {
		t.Fatalf("回查: %v", err)
	}
	if string(row.GradeType) != "sorting" || row.GradeCode != "KEEP" {
		t.Errorf("type/code 被请求体改动了: %s/%s", row.GradeType, row.GradeCode)
	}
	if row.GradeName != "新名" {
		t.Errorf("GradeName = %q，期望 新名", row.GradeName)
	}
}

func TestGradeDefinitionHandler_DeactivateViaUpdate(t *testing.T) {
	router, svc, client := setupGradeDefinitionRouter(t)
	ctx := context.Background()

	created, err := svc.CreateGradeDefinition(ctx, &service.CreateGradeDefinitionRequest{
		GradeType: "weight", GradeCode: "W9", GradeName: "重量九级",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	w := doJSON(t, router, http.MethodPut, "/v1/grade-definitions/"+created.ID,
		`{"is_active":false}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200; body=%s", w.Code, w.Body.String())
	}

	id, _ := uuid.Parse(created.ID)
	row, err := client.Grade.Get(ctx, id)
	if err != nil {
		t.Fatalf("回查: %v", err)
	}
	if row.IsActive {
		t.Error("is_active 仍为 true：停用未生效（不做 DELETE，只能用 is_active=false 停用）")
	}
}

func TestGradeDefinitionHandler_ListFilters(t *testing.T) {
	router, svc, _ := setupGradeDefinitionRouter(t)
	ctx := context.Background()

	reqs := []service.CreateGradeDefinitionRequest{
		{GradeType: "sorting", GradeCode: "A", GradeName: "分拣A", SortOrder: 1},
		{GradeType: "vision", GradeCode: "A", GradeName: "外观A", SortOrder: 0},
	}
	for i := range reqs {
		row, err := svc.CreateGradeDefinition(ctx, &reqs[i])
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		if reqs[i].GradeType == "vision" {
			if _, err := svc.UpdateGradeDefinition(ctx, row.ID, &service.UpdateGradeDefinitionRequest{
				IsActive: gdBoolPtr(false),
			}); err != nil {
				t.Fatalf("deactivate: %v", err)
			}
		}
	}

	cases := []struct {
		query     string
		wantLen   int
		wantTypes []string
	}{
		{"", 2, nil},
		{"?grade_type=sorting", 1, []string{"sorting"}},
		{"?is_active=true", 1, []string{"sorting"}},
		{"?is_active=false", 1, []string{"vision"}},
		{"?grade_type=vision&is_active=false", 1, []string{"vision"}},
		{"?grade_type=vision&is_active=true", 0, nil},
	}

	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			w := doJSON(t, router, http.MethodGet, "/v1/grade-definitions"+tc.query, "")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d，期望 200; body=%s", w.Code, w.Body.String())
			}
			var resp struct {
				Data []struct {
					GradeType string `json:"grade_type"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("解析响应失败: %v", err)
			}
			if len(resp.Data) != tc.wantLen {
				t.Fatalf("行数 = %d，期望 %d; body=%s", len(resp.Data), tc.wantLen, w.Body.String())
			}
			for i, want := range tc.wantTypes {
				if resp.Data[i].GradeType != want {
					t.Errorf("第 %d 行类型 = %q，期望 %q", i, resp.Data[i].GradeType, want)
				}
			}
		})
	}
}

func TestGradeDefinitionHandler_ListInvalidFilter400(t *testing.T) {
	router, _, _ := setupGradeDefinitionRouter(t)

	cases := []string{
		"/v1/grade-definitions?grade_type=nope",
		"/v1/grade-definitions?is_active=maybe",
	}
	for _, path := range cases {
		t.Run(path, func(t *testing.T) {
			w := doJSON(t, router, http.MethodGet, path, "")
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d，期望 400; body=%s", w.Code, w.Body.String())
			}
			if code := decodeErrorCode(t, w); code != 10001 {
				t.Errorf("code = %d，期望 10001", code)
			}
		})
	}
}
