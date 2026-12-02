package warehouse

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/shared/model"
)

// TestAllocateSlot_BumpsRev 验证库位预留也递增 rev。
//
// 预留是本地事实变更：若不递增，边端重启后全量拉取会用中心旧行
// （仍是 empty）整行覆盖，库位被打回空闲，下一车会分到同一个位置。
// 与入库/出库同一语义（那两个入口已经递增）。
func TestAllocateSlot_BumpsRev(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := inboundTestDB(t)
	wh := model.Warehouse{Code: "WH-ALLOC", Name: "预留库", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&wh)
	slot := model.WarehouseSlot{WarehouseID: wh.ID, RowNo: 1, ColNo: 1, LayerNo: 1,
		Status: "empty", Rev: 0}
	db.Create(&slot)

	h := &handler{db: db, edgeID: "edge-alloc"}
	r := gin.New()
	r.POST("/warehouses/:id/allocate", h.allocateSlot)

	w := postJSON(t, r, "/warehouses/1/allocate", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("allocate status = %d, body = %s", w.Code, w.Body.String())
	}

	var after model.WarehouseSlot
	db.First(&after, slot.ID)
	if after.Status != "reserved" {
		t.Fatalf("status = %q, want reserved", after.Status)
	}
	if after.Rev != 1 {
		t.Fatalf("rev = %d, want 1（不递增则下行旧值会把预留打回空闲）", after.Rev)
	}
}
