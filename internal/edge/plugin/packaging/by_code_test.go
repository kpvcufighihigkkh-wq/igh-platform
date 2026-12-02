package packaging

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/igh-platform/igh-platform/internal/shared/model"
)

// byCodeResp 只断言页面真正会用的字段，避免测试绑死内部列。
type byCodeResp struct {
	Code int `json:"code"`
	Data struct {
		ID              int64  `json:"id"`
		Code            string `json:"code"`
		LotID           int64  `json:"lot_id"`
		CurrentPosition string `json:"current_position"`
		Grade           string `json:"grade"`
	} `json:"data"`
}

func getByCode(t *testing.T, r *gin.Engine, code string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/bobbins/by-code?code="+url.QueryEscape(code), nil))
	return w
}

// TestGetBobbinByCode_Hit 验证按标签编码能查到上料所需的 id 与位置。
//
// 扫码枪读出的是标签编码而不是自增 id；包装工位提交上料必须先把编码
// 换算成 id，否则现场只能手敲 id，扫码入口等于走不通。
func TestGetBobbinByCode_Hit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newPackagingTestDB(t)
	h := &handler{db: db}
	r := gin.New()
	r.GET("/bobbins/by-code", h.getBobbinByCode)

	lot := model.Lot{Code: "LOT-1", Status: "active"}
	db.Create(&lot)
	b := model.Bobbin{
		Code: "BX-2026-0001", LotID: lot.ID, PlaceInWinder: 3,
		Status: "completed", CurrentPosition: "warehouse", FinalGrade: "AA",
	}
	db.Create(&b)

	w := getByCode(t, r, b.Code)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp byCodeResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败：%v", err)
	}
	if resp.Data.ID != b.ID {
		t.Errorf("id = %d, want %d", resp.Data.ID, b.ID)
	}
	if resp.Data.Code != b.Code {
		t.Errorf("code = %q, want %q", resp.Data.Code, b.Code)
	}
	if resp.Data.LotID != lot.ID {
		t.Errorf("lot_id = %d, want %d", resp.Data.LotID, lot.ID)
	}
	if resp.Data.CurrentPosition != "warehouse" {
		t.Errorf("current_position = %q, want warehouse", resp.Data.CurrentPosition)
	}
	if resp.Data.Grade != "AA" {
		t.Errorf("grade = %q, want AA", resp.Data.Grade)
	}
}

// TestGetBobbinByCode_GradeFallsBackToSortingGrade 验证未做最终判级的锭
// 用分拣等级顶上，页面不至于只剩一个空等级。
func TestGetBobbinByCode_GradeFallsBackToSortingGrade(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newPackagingTestDB(t)
	h := &handler{db: db}
	r := gin.New()
	r.GET("/bobbins/by-code", h.getBobbinByCode)

	b := model.Bobbin{Code: "BX-2026-0002", LotID: 1, Status: "completed",
		CurrentPosition: "packing", SortingGrade: "A1"}
	db.Create(&b)

	w := getByCode(t, r, b.Code)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp byCodeResp
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Data.Grade != "A1" {
		t.Errorf("grade = %q, want A1（final_grade 为空时回退 sorting_grade）", resp.Data.Grade)
	}
}

// TestGetBobbinByCode_NotFound 验证扫到库里没有的码返回 404。
//
// 扫错、贴错、别的产线的锭是现场常态；404 让页面能说"查无此丝饼"，
// 而不是把查询失败笼统报成系统故障。
func TestGetBobbinByCode_NotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newPackagingTestDB(t)
	h := &handler{db: db}
	r := gin.New()
	r.GET("/bobbins/by-code", h.getBobbinByCode)

	w := getByCode(t, r, "BX-NOT-EXISTS")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body = %s", w.Code, w.Body.String())
	}
}

// TestGetBobbinByCode_EmptyCode 验证空编码返回 400。
//
// 空串在 bobbins.code 上不是有效业务键（部分唯一索引允许空串），
// 放行查询会命中任意一条无码的存量行，上料就会挂到错误的锭上。
func TestGetBobbinByCode_EmptyCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newPackagingTestDB(t)
	h := &handler{db: db}
	r := gin.New()
	r.GET("/bobbins/by-code", h.getBobbinByCode)

	for _, code := range []string{"", "   "} {
		w := getByCode(t, r, code)
		if w.Code != http.StatusBadRequest {
			t.Errorf("code = %q: status = %d, want 400, body = %s", code, w.Code, w.Body.String())
		}
	}
}
