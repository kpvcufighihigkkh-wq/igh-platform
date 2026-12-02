package order

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// V5-G1：状态冲突必须映射为 409，不能让调用方以为操作成功。
func newOrderTestRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&model.PickingOrder{}, &model.PackingOrder{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	NewHandler(service.NewOrderService(db)).RegisterRoutes(r.Group("/api"))
	return r, db
}

// call 发一次 PUT，返回状态码和解析后的响应体。
func call(t *testing.T, r *gin.Engine, path string) (int, types.Response) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, path, nil)
	r.ServeHTTP(w, req)
	var resp types.Response
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应失败: %v (%s)", err, w.Body.String())
		}
	}
	return w.Code, resp
}

func TestPickingOrderAPI_LegalTransitions(t *testing.T) {
	r, db := newOrderTestRouter(t)
	o := model.PickingOrder{LotID: 1, WarehouseID: 1, GradeCode: "AA", Quantity: 24, Status: "pending"}
	db.Create(&o)

	if code, resp := call(t, r, "/api/picking-orders/"+itoa(o.ID)+"/start"); code != http.StatusOK {
		t.Fatalf("start code = %d, want 200, resp=%+v", code, resp)
	}
	if code, resp := call(t, r, "/api/picking-orders/"+itoa(o.ID)+"/complete"); code != http.StatusOK {
		t.Fatalf("complete code = %d, want 200, resp=%+v", code, resp)
	}
}

func TestPickingOrderAPI_RepeatStartConflict(t *testing.T) {
	r, db := newOrderTestRouter(t)
	o := model.PickingOrder{LotID: 1, WarehouseID: 1, GradeCode: "AA", Quantity: 24, Status: "pending"}
	db.Create(&o)

	if code, _ := call(t, r, "/api/picking-orders/"+itoa(o.ID)+"/start"); code != http.StatusOK {
		t.Fatalf("首次 start code = %d, want 200", code)
	}
	code, resp := call(t, r, "/api/picking-orders/"+itoa(o.ID)+"/start")
	if code != http.StatusConflict {
		t.Fatalf("重复 start code = %d, want 409", code)
	}
	if !strings.Contains(resp.Message, "状态") {
		t.Errorf("message = %q, want 中文状态提示", resp.Message)
	}
}

func TestPickingOrderAPI_RepeatCompleteConflict(t *testing.T) {
	r, db := newOrderTestRouter(t)
	o := model.PickingOrder{LotID: 1, WarehouseID: 1, GradeCode: "AA", Quantity: 24, Status: "in_progress"}
	db.Create(&o)

	if code, _ := call(t, r, "/api/picking-orders/"+itoa(o.ID)+"/complete"); code != http.StatusOK {
		t.Fatalf("首次 complete code = %d, want 200", code)
	}
	if code, resp := call(t, r, "/api/picking-orders/"+itoa(o.ID)+"/complete"); code != http.StatusConflict {
		t.Fatalf("重复 complete code = %d, want 409, resp=%+v", code, resp)
	}
}

func TestPickingOrderAPI_UnknownIDConflict(t *testing.T) {
	r, _ := newOrderTestRouter(t)

	if code, resp := call(t, r, "/api/picking-orders/404404/start"); code != http.StatusConflict {
		t.Fatalf("未知 id start code = %d, want 409, resp=%+v", code, resp)
	}
	if code, resp := call(t, r, "/api/picking-orders/404404/complete"); code != http.StatusConflict {
		t.Fatalf("未知 id complete code = %d, want 409, resp=%+v", code, resp)
	}
}

func TestPackingOrderAPI_RepeatStartConflict(t *testing.T) {
	r, db := newOrderTestRouter(t)
	o := model.PackingOrder{PalletizerID: 13, LotID: 1, GradeCode: "AA", TargetQuantity: 48, Status: "pending"}
	db.Create(&o)

	if code, _ := call(t, r, "/api/packing-orders/"+itoa(o.ID)+"/start"); code != http.StatusOK {
		t.Fatalf("首次 start code = %d, want 200", code)
	}
	if code, resp := call(t, r, "/api/packing-orders/"+itoa(o.ID)+"/start"); code != http.StatusConflict {
		t.Fatalf("重复 start code = %d, want 409, resp=%+v", code, resp)
	}
	if code, resp := call(t, r, "/api/packing-orders/404404/start"); code != http.StatusConflict {
		t.Fatalf("未知 id start code = %d, want 409, resp=%+v", code, resp)
	}
}

// 中心包装单完成接口：合法完成 200，重复完成与未知 id 均 409。
func TestPackingOrderAPI_Complete(t *testing.T) {
	r, db := newOrderTestRouter(t)
	o := model.PackingOrder{PalletizerID: 13, LotID: 1, GradeCode: "AA", TargetQuantity: 48, Status: "in_progress"}
	db.Create(&o)

	if code, resp := call(t, r, "/api/packing-orders/"+itoa(o.ID)+"/complete"); code != http.StatusOK {
		t.Fatalf("complete code = %d, want 200, resp=%+v", code, resp)
	}
	var got model.PackingOrder
	db.First(&got, o.ID)
	if got.Status != "completed" || got.CompletedAt == nil {
		t.Fatalf("order = %+v，want completed 且 completed_at 非空", got)
	}
	if code, resp := call(t, r, "/api/packing-orders/"+itoa(o.ID)+"/complete"); code != http.StatusConflict {
		t.Fatalf("重复 complete code = %d, want 409, resp=%+v", code, resp)
	}
	if code, resp := call(t, r, "/api/packing-orders/404404/complete"); code != http.StatusConflict {
		t.Fatalf("未知 id complete code = %d, want 409, resp=%+v", code, resp)
	}

	// pending 不能直接完成：必须先开始，否则会留下“未开工却有完成时间”的单。
	pending := model.PackingOrder{PalletizerID: 13, LotID: 1, GradeCode: "AA", TargetQuantity: 48, Status: "pending"}
	db.Create(&pending)
	if code, resp := call(t, r, "/api/packing-orders/"+itoa(pending.ID)+"/complete"); code != http.StatusConflict {
		t.Fatalf("pending complete code = %d, want 409, resp=%+v", code, resp)
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
