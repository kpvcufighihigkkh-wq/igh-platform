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

// 包装工位的标记（上料 packing / 出垛 pallet / 库位预留 reserved）
// 都是本地事实，中心那份旧行不得覆盖。
//
// 这些入口曾经不递增 rev：重启后全量拉取会把标记整行覆盖回中心旧值，
// 追溯链断掉且没有告警。这个用例把三类标记放在同一次下行里验证。
func TestInbound_PositionMarksSurviveOlderCenter(t *testing.T) {
	db := inboundTestDB(t)
	db.Create(&model.Bobbin{ID: 1, Code: "INC-1", Status: "completed",
		CurrentPosition: "packing", Rev: 1})
	db.Create(&model.Bobbin{ID: 2, Code: "INC-2", Status: "packed",
		CurrentPosition: "pallet", Rev: 4})
	db.Create(&model.WarehouseSlot{ID: 10, WarehouseID: 1, RowNo: 1, ColNo: 1, LayerNo: 1,
		Status: "reserved", Rev: 1})

	in := NewInbound(nil, db, plugin.SyncSpec{})
	bobbinTable := plugin.SyncTable{Model: &model.Bobbin{}, Strategy: "upsert"}
	slotTable := plugin.SyncTable{Model: &model.WarehouseSlot{}, Strategy: "upsert"}

	// 中心仍是上料/出垛/预留之前的旧行。
	if err := in.applyRecords(bobbinTable, []json.RawMessage{
		json.RawMessage(`{"id":1,"code":"INC-1","status":"completed","current_position":"warehouse","rev":0}`),
		json.RawMessage(`{"id":2,"code":"INC-2","status":"completed","current_position":"packing","rev":3}`),
	}); err != nil {
		t.Fatalf("apply bobbins: %v", err)
	}
	if err := in.applyRecords(slotTable, []json.RawMessage{
		json.RawMessage(`{"id":10,"warehouse_id":1,"row_no":1,"col_no":1,"layer_no":1,"status":"empty","rev":0}`),
	}); err != nil {
		t.Fatalf("apply slots: %v", err)
	}

	var b1, b2 model.Bobbin
	db.First(&b1, 1)
	db.First(&b2, 2)
	if b1.CurrentPosition != "packing" || b1.Rev != 1 {
		t.Fatalf("上料标记被覆盖: %+v", b1)
	}
	if b2.CurrentPosition != "pallet" || b2.Status != "packed" || b2.Rev != 4 {
		t.Fatalf("出垛标记被覆盖: %+v", b2)
	}
	var slot model.WarehouseSlot
	db.First(&slot, 10)
	if slot.Status != "reserved" || slot.Rev != 1 {
		t.Fatalf("库位预留被覆盖: %+v", slot)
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
