package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/protocol"
	"gorm.io/gorm"
)

func warehouseMovementTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&model.Warehouse{}, &model.EdgeEventRecord{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedWarehouseEvent(t *testing.T, db *gorm.DB, id, eventType string, at time.Time, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	rec := model.EdgeEventRecord{
		EdgeID:     "edge-1",
		EventID:    id,
		EventType:  eventType,
		OccurredAt: at,
		Payload:    string(raw),
		Status:     "processed",
		ReceivedAt: at.Add(time.Second),
	}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatal(err)
	}
}

func int64Ptr(v int64) *int64 { return &v }

func TestListMovements_FiltersByWarehouseAndParsesPayload(t *testing.T) {
	db := warehouseMovementTestDB(t)
	whA := model.Warehouse{Code: "WH-A", Name: "A", Rows: 1, Cols: 1, Layers: 1}
	whB := model.Warehouse{Code: "WH-B", Name: "B", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&whA)
	db.Create(&whB)

	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	// 入库：带占用物与批次
	seedWarehouseEvent(t, db, "in-1", protocol.EventWarehouseIn, base, map[string]any{
		"warehouse_code": "WH-A",
		"slot":           map[string]any{"row": 1, "col": 2, "layer": 3},
		"occupant_type":  "trolley",
		"occupant_id":    101,
		"lot_id":         7,
	})
	// 出库：边端只上报库位，不带占用物
	seedWarehouseEvent(t, db, "out-1", protocol.EventWarehouseOut, base.Add(time.Hour), map[string]any{
		"warehouse_code": "WH-A",
		"slot":           map[string]any{"row": 1, "col": 2, "layer": 3},
	})
	// 其它仓库必须被过滤掉
	seedWarehouseEvent(t, db, "in-b", protocol.EventWarehouseIn, base.Add(2*time.Hour), map[string]any{
		"warehouse_code": "WH-B",
		"slot":           map[string]any{"row": 9, "col": 9, "layer": 9},
		"occupant_type":  "pallet",
	})
	// 非仓库事件必须被过滤掉
	seedWarehouseEvent(t, db, "doff-1", protocol.EventDoffing, base.Add(3*time.Hour), map[string]any{
		"warehouse_code": "WH-A",
	})
	// 坏 payload 必须跳过，而不是产生一条错库位
	if err := db.Create(&model.EdgeEventRecord{
		EdgeID: "edge-1", EventID: "bad-1", EventType: protocol.EventWarehouseIn,
		OccurredAt: base.Add(4 * time.Hour), Payload: "{not-json", Status: "processed",
		ReceivedAt: base.Add(4 * time.Hour),
	}).Error; err != nil {
		t.Fatal(err)
	}

	got, err := NewWarehouseService(db).ListMovements(whA.ID, 50)
	if err != nil {
		t.Fatalf("ListMovements: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2: %+v", len(got), got)
	}

	// 新→旧：出库在前
	if got[0].Direction != "out" || got[0].EventID != "out-1" {
		t.Fatalf("first = %+v, want out-1 out", got[0])
	}
	if got[0].Row != 1 || got[0].Col != 2 || got[0].Layer != 3 {
		t.Fatalf("out slot = %d-%d-%d", got[0].Row, got[0].Col, got[0].Layer)
	}
	if got[0].OccupantID != nil || got[0].LotID != nil {
		t.Fatalf("outbound should not carry occupant/lot: %+v", got[0])
	}

	if got[1].Direction != "in" || got[1].EventID != "in-1" {
		t.Fatalf("second = %+v, want in-1 in", got[1])
	}
	if got[1].OccupantType != "trolley" {
		t.Fatalf("occupant_type = %q", got[1].OccupantType)
	}
	if got[1].OccupantID == nil || *got[1].OccupantID != 101 {
		t.Fatalf("occupant_id = %v", got[1].OccupantID)
	}
	if got[1].LotID == nil || *got[1].LotID != 7 {
		t.Fatalf("lot_id = %v", got[1].LotID)
	}
	if got[1].Status != "processed" {
		t.Fatalf("status = %q", got[1].Status)
	}
	if !got[1].OccurredAt.Equal(base) {
		t.Fatalf("occurred_at = %v, want %v", got[1].OccurredAt, base)
	}
}

func TestListMovements_Limit(t *testing.T) {
	db := warehouseMovementTestDB(t)
	wh := model.Warehouse{Code: "WH-A", Name: "A", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&wh)

	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		seedWarehouseEvent(t, db, fmt.Sprintf("in-%d", i), protocol.EventWarehouseIn,
			base.Add(time.Duration(i)*time.Minute), map[string]any{
				"warehouse_code": "WH-A",
				"slot":           map[string]any{"row": 1, "col": 1, "layer": 1},
				"occupant_type":  "trolley",
			})
	}

	svc := NewWarehouseService(db)
	got, err := svc.ListMovements(wh.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].EventID != "in-2" {
		t.Fatalf("limit=1 got %+v, want latest in-2", got)
	}

	// limit<=0 走默认 50，不能返回空
	got, err = svc.ListMovements(wh.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("default limit got %d, want 3", len(got))
	}
}

func TestListMovements_EmptyReturnsEmptySlice(t *testing.T) {
	db := warehouseMovementTestDB(t)
	wh := model.Warehouse{Code: "WH-A", Name: "A", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&wh)

	got, err := NewWarehouseService(db).ListMovements(wh.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("empty result must be an empty slice so JSON is [] not null")
	}
	if len(got) != 0 {
		t.Fatalf("len = %d, want 0", len(got))
	}
}

func TestListMovements_UnknownWarehouse(t *testing.T) {
	db := warehouseMovementTestDB(t)
	_, err := NewWarehouseService(db).ListMovements(999, 50)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("err = %v, want gorm.ErrRecordNotFound", err)
	}
}
