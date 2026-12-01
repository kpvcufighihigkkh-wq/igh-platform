package sync

import (
	"encoding/json"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/edge/plugin"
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
	if err := db.AutoMigrate(&model.Bobbin{}, &model.WarehouseSlot{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// 下行拉取绝不能覆盖"本地已改、尚未上行"的丝饼事实。
func TestInbound_BobbinRevGuardSkipsOlder(t *testing.T) {
	db := inboundTestDB(t)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", SortingGrade: "AA", Rev: 2})

	in := NewInbound(nil, db, plugin.SyncSpec{})
	// 中心还是旧版本（rev=1）——应整行跳过，保留本地判级结果。
	raw := json.RawMessage(`{"id":1,"code":"B1","sorting_grade":"AAA","final_grade":"AAA","rev":1}`)
	if err := in.applyRecords(plugin.SyncTable{Model: &model.Bobbin{}, Strategy: "upsert"}, []json.RawMessage{raw}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	var b model.Bobbin
	db.First(&b, 1)
	if b.SortingGrade != "AA" || b.Rev != 2 {
		t.Fatalf("旧版本下行覆盖了本地事实: %+v", b)
	}

	// 中心版本不落后时应覆盖（含派生列）。
	newer := json.RawMessage(`{"id":1,"code":"B1","sorting_grade":"AAA","final_grade":"AAA","rev":3}`)
	if err := in.applyRecords(plugin.SyncTable{Model: &model.Bobbin{}, Strategy: "upsert"}, []json.RawMessage{newer}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	db.First(&b, 1)
	if b.SortingGrade != "AAA" || b.FinalGrade != "AAA" || b.Rev != 3 {
		t.Fatalf("中心较新版本应覆盖: %+v", b)
	}
}

// 库位同样受 rev 守卫。
func TestInbound_WarehouseSlotRevGuard(t *testing.T) {
	db := inboundTestDB(t)
	db.Create(&model.WarehouseSlot{ID: 10, WarehouseID: 1, RowNo: 1, ColNo: 1, LayerNo: 1,
		Status: "occupied", OccupantCode: "P1", Rev: 4})

	in := NewInbound(nil, db, plugin.SyncSpec{})
	raw := json.RawMessage(`{"id":10,"warehouse_id":1,"row_no":1,"col_no":1,"layer_no":1,"status":"empty","occupant_code":"","rev":2}`)
	if err := in.applyRecords(plugin.SyncTable{Model: &model.WarehouseSlot{}, Strategy: "upsert"}, []json.RawMessage{raw}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	var slot model.WarehouseSlot
	db.First(&slot, 10)
	if slot.Status != "occupied" || slot.OccupantCode != "P1" {
		t.Fatalf("旧版本下行覆盖了本地库位事实: %+v", slot)
	}
}
