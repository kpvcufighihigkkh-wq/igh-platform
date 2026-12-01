package warehouse

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func inboundTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&model.Warehouse{}, &model.WarehouseSlot{},
		&model.Lot{}, &outbox.Op{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func postJSON(t *testing.T, r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// 手工入库：本地库位占用并带编码，outbox 记一条基于旧 rev 的 warehouse.in。
func TestInbound_EnqueuesOutbox(t *testing.T) {
	db := inboundTestDB(t)
	wh := model.Warehouse{Code: "WH1", Name: "一号库", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&wh)
	db.Create(&model.WarehouseSlot{WarehouseID: wh.ID, RowNo: 1, ColNo: 2, LayerNo: 3, Status: "empty", Rev: 2})

	r := gin.New()
	h := &handler{db: db, edgeID: "edge-w"}
	r.POST("/warehouses/:id/inbound", h.inbound)

	w := postJSON(t, r, "/warehouses/1/inbound", map[string]any{
		"row": 1, "col": 2, "layer": 3,
		"occupant_type": "pallet", "occupant_code": "P1",
	})
	if w.Code != 200 {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	var slot model.WarehouseSlot
	db.Where("warehouse_id = ?", wh.ID).First(&slot)
	if slot.Status != "occupied" || slot.OccupantCode != "P1" || slot.Rev != 3 {
		t.Fatalf("slot = %+v", slot)
	}

	var op outbox.Op
	if err := db.First(&op).Error; err != nil {
		t.Fatalf("outbox 无记录: %v", err)
	}
	if op.EventType != outbox.EventWarehouseIn || op.BizRev != 2 {
		t.Fatalf("op = %+v", op)
	}
	if want := warehouseKey("WH1", 1, 2, 3); op.BizKey != want {
		t.Fatalf("biz_key = %q, want %q", op.BizKey, want)
	}
}

// 出库同样入队，并以出库前的 rev 作为基础版本。
func TestOutbound_EnqueuesOutbox(t *testing.T) {
	db := inboundTestDB(t)
	wh := model.Warehouse{Code: "WH1", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&wh)
	db.Create(&model.WarehouseSlot{WarehouseID: wh.ID, RowNo: 1, ColNo: 1, LayerNo: 1,
		Status: "occupied", OccupantCode: "P1", Rev: 5})

	r := gin.New()
	h := &handler{db: db, edgeID: "edge-w"}
	r.POST("/warehouses/:id/outbound", h.outbound)

	w := postJSON(t, r, "/warehouses/1/outbound", map[string]any{"row": 1, "col": 1, "layer": 1})
	if w.Code != 200 {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	var slot model.WarehouseSlot
	db.Where("warehouse_id = ?", wh.ID).First(&slot)
	if slot.Status != "empty" || slot.OccupantCode != "" || slot.Rev != 6 {
		t.Fatalf("slot = %+v", slot)
	}

	var op outbox.Op
	if err := db.First(&op).Error; err != nil {
		t.Fatalf("outbox 无记录: %v", err)
	}
	if op.EventType != outbox.EventWarehouseOut || op.BizRev != 5 {
		t.Fatalf("op = %+v", op)
	}
}
