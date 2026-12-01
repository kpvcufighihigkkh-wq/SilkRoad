package v1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	centerv1 "github.com/yourusername/igh-silkroad/api/center/v1"
	"github.com/yourusername/igh-silkroad/internal/database/ent"
	"github.com/yourusername/igh-silkroad/internal/database/ent/bobbin"
	"github.com/yourusername/igh-silkroad/internal/database/ent/lot"
	"github.com/yourusername/igh-silkroad/internal/service"
)

func setupBobbinListTest(t *testing.T) (*gin.Engine, *ent.Client) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	client := setupTestClientShared(t)

	h := centerv1.NewBobbinHandler(service.NewBobbinService(client))

	router := gin.New()
	router.GET("/v1/bobbins", h.ListBobbins)

	return router, client
}

// seedBobbinsForListHandler 造与 service 层同构的样本：两个托盘各 2/1 枚，
// 另有一枚桶内、一枚箱内、一枚未装容器。
//
// 这里不复用 service 包的测试夹具：api 层测试只能看到 ent 与 handler，
// 跨包共享夹具会把两个包的测试耦在一起（改一处两边红），而夹具本身只有二十行。
func seedBobbinsForListHandler(t *testing.T, client *ent.Client) (palletID, barrelID, cartonID string) {
	t.Helper()
	ctx := context.Background()

	lotRow, err := client.Lot.Create().
		SetLotNumber("LOT-API-CONTAINER").
		SetProductType(lot.ProductType("FDY")).
		SetPlannedQuantity(100).
		Save(ctx)
	if err != nil {
		t.Fatalf("create lot: %v", err)
	}

	palletA, err := client.Pallet.Create().SetPalletCode("PLT-API-A").SetLotID(lotRow.ID).Save(ctx)
	if err != nil {
		t.Fatalf("create pallet A: %v", err)
	}
	palletB, err := client.Pallet.Create().SetPalletCode("PLT-API-B").SetLotID(lotRow.ID).Save(ctx)
	if err != nil {
		t.Fatalf("create pallet B: %v", err)
	}
	barrelRow, err := client.Barrel.Create().SetBarrelNumber("BRL-API-1").SetLotID(lotRow.ID).Save(ctx)
	if err != nil {
		t.Fatalf("create barrel: %v", err)
	}
	cartonRow, err := client.Carton.Create().SetCartonNumber("CTN-API-1").SetLotID(lotRow.ID).Save(ctx)
	if err != nil {
		t.Fatalf("create carton: %v", err)
	}

	seeds := []struct {
		number string
		pos    int
		status bobbin.Status
		pallet *ent.Pallet
		barrel *ent.Barrel
		carton *ent.Carton
	}{
		{"API-P-A1", 1, bobbin.StatusCompleted, palletA, nil, nil},
		{"API-P-A2", 2, bobbin.StatusProducing, palletA, nil, nil},
		{"API-P-B1", 3, bobbin.StatusCompleted, palletB, nil, nil},
		{"API-R-1", 4, bobbin.StatusProducing, nil, barrelRow, nil},
		{"API-C-1", 5, bobbin.StatusCompleted, nil, nil, cartonRow},
		{"API-N-1", 6, bobbin.StatusProducing, nil, nil, nil},
	}
	for _, s := range seeds {
		builder := client.Bobbin.Create().
			SetBobbinNumber(s.number).
			SetLotID(lotRow.ID).
			SetSpinningPosition(s.pos).
			SetGrossWeight(1.5).
			SetNetWeight(1.2).
			SetStatus(s.status)
		if s.pallet != nil {
			builder.SetPalletID(s.pallet.ID)
		}
		if s.barrel != nil {
			builder.SetBarrelID(s.barrel.ID)
		}
		if s.carton != nil {
			builder.SetCartonID(s.carton.ID)
		}
		if _, err := builder.Save(ctx); err != nil {
			t.Fatalf("create bobbin %s: %v", s.number, err)
		}
	}

	return palletA.ID.String(), barrelRow.ID.String(), cartonRow.ID.String()
}

type bobbinListResponse struct {
	Data []struct {
		BobbinNumber string  `json:"bobbin_number"`
		Status       string  `json:"status"`
		PalletID     *string `json:"pallet_id"`
	} `json:"data"`
	Pagination struct {
		Page     int `json:"page"`
		PageSize int `json:"page_size"`
		Total    int `json:"total"`
	} `json:"pagination"`
}

func getBobbinList(t *testing.T, router *gin.Engine, query string) (int, bobbinListResponse) {
	t.Helper()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/bobbins"+query, nil)
	router.ServeHTTP(w, req)

	var resp bobbinListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v; body=%s", err, w.Body.String())
	}
	return w.Code, resp
}

// handler 必须把三个容器参数原样映射到 service 的过滤条件。
//
// service 层测试直接调用 svc.ListBobbins，不经过 handler；若 handler 里
// 漏读某个 c.Query，service 测试仍然全绿而接口口径依旧缺失。
func TestBobbinHandler_ListBobbins_FiltersByContainer(t *testing.T) {
	router, client := setupBobbinListTest(t)
	palletID, barrelID, cartonID := seedBobbinsForListHandler(t, client)

	cases := []struct {
		name      string
		query     string
		wantTotal int
		wantAll   string
	}{
		{"pallet_id", "?pallet_id=" + palletID + "&page_size=100", 2, "API-P-A1,API-P-A2"},
		{"barrel_id", "?barrel_id=" + barrelID + "&page_size=100", 1, "API-R-1"},
		{"carton_id", "?carton_id=" + cartonID + "&page_size=100", 1, "API-C-1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, resp := getBobbinList(t, router, tc.query)
			if code != http.StatusOK {
				t.Fatalf("status = %d, want 200", code)
			}
			if resp.Pagination.Total != tc.wantTotal {
				t.Errorf("pagination.total = %d, want %d", resp.Pagination.Total, tc.wantTotal)
			}
			got := make([]string, 0, len(resp.Data))
			for _, b := range resp.Data {
				got = append(got, b.BobbinNumber)
			}
			sort.Strings(got)
			want := strings.Split(tc.wantAll, ",")
			sort.Strings(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("返回 = %v, want %v", got, want)
			}
		})
	}
}

// 容器过滤与 status 组合必须同时生效。
func TestBobbinHandler_ListBobbins_ContainerAndStatus(t *testing.T) {
	router, client := setupBobbinListTest(t)
	palletID, _, _ := seedBobbinsForListHandler(t, client)

	code, resp := getBobbinList(t, router, "?pallet_id="+palletID+"&status=completed&page_size=100")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if resp.Pagination.Total != 1 {
		t.Errorf("pagination.total = %d, want 1", resp.Pagination.Total)
	}
	if len(resp.Data) != 1 || resp.Data[0].BobbinNumber != "API-P-A1" {
		t.Errorf("返回 = %+v, want 恰好 API-P-A1", resp.Data)
	}
	if resp.Data[0].PalletID == nil || *resp.Data[0].PalletID != palletID {
		t.Errorf("pallet_id = %v, want %s", resp.Data[0].PalletID, palletID)
	}
}

// 回归：不带新参数时接口结果与改动前一致（全量 6 枚）。
func TestBobbinHandler_ListBobbins_NoFilterRegression(t *testing.T) {
	router, client := setupBobbinListTest(t)
	seedBobbinsForListHandler(t, client)

	code, resp := getBobbinList(t, router, "?page_size=100")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if resp.Pagination.Total != 6 {
		t.Errorf("pagination.total = %d, want 6", resp.Pagination.Total)
	}
	if len(resp.Data) != 6 {
		t.Errorf("返回 %d 枚, want 6", len(resp.Data))
	}
}

// 非法 UUID 必须返回 400，而不是静默返回全量。
//
// 本用例钉住「返回 400」这一选择（另一个可接受口径是空集）：
// 静默退化成全量会让前端把「容器不存在/参数拼错」显示成「这个托盘装了全厂丝饼」。
func TestBobbinHandler_ListBobbins_MalformedUUIDReturns400(t *testing.T) {
	router, client := setupBobbinListTest(t)
	seedBobbinsForListHandler(t, client)

	for _, param := range []string{"lot_id", "pallet_id", "barrel_id", "carton_id"} {
		t.Run(param, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/bobbins?"+param+"=not-a-uuid", nil)
			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
			}

			var resp struct {
				Code int `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("解析响应失败: %v; body=%s", err, w.Body.String())
			}
			if resp.Code != 10001 {
				t.Errorf("code = %d, want 10001（入参错误）", resp.Code)
			}
		})
	}
}
