package service

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func opTestDB(t *testing.T) *gorm.DB {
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

	if err := db.AutoMigrate(
		&model.Lot{}, &model.Bobbin{}, &model.WeighingRule{},
		&model.ProductionLine{}, &model.Doffing{}, &model.Trolley{},
		&model.Pallet{}, &model.Warehouse{}, &model.WarehouseSlot{},
		&model.PackingOrder{}, &model.PickingOrder{}, &model.PalletBobbin{}, &model.EdgeOp{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestProcessBatch_SortingApplied(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", LotID: lot.ID, Rev: 0})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey:     "edge-1|sorting.set|B1|0",
		EventType: "sorting.set",
		BizKey:    "B1",
		BizRev:    0,
		Payload:   mustJSON(t, map[string]any{"bobbin_code": "B1", "grade": "AA", "defect_code": "D1"}),
	}})
	if len(res) != 1 || res[0].Status != OpApplied {
		t.Fatalf("results = %+v", res)
	}

	var b model.Bobbin
	db.First(&b, 1)
	if b.SortingGrade != "AA" || b.DefectCode != "D1" || b.Rev != 1 || b.FinalGrade != "AA" {
		t.Fatalf("bobbin = %+v", b)
	}
	if got := res[0].Result["rev"]; got != float64(1) && got != int64(1) {
		t.Fatalf("result rev = %v", got)
	}
}

// 重复 op_key 必须回放同一结果且不再产生副作用。
func TestProcessBatch_DuplicateReplay(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", Rev: 0})
	svc := NewEdgeOpService(db)
	in := []OpsInput{{
		OpKey: "edge-1|sorting.set|B1|0", EventType: "sorting.set", BizKey: "B1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{"bobbin_code": "B1", "grade": "AA"}),
	}}

	first := svc.ProcessBatch("edge-1", in)
	if first[0].Status != OpApplied {
		t.Fatalf("first = %+v", first)
	}

	// 篡改业务行，若第二次仍有副作用就会被改回来。
	db.Model(&model.Bobbin{}).Where("id = 1").Update("sorting_grade", "TAMPERED")

	second := svc.ProcessBatch("edge-1", in)
	if second[0].Status != OpApplied {
		t.Fatalf("second = %+v", second)
	}
	var b model.Bobbin
	db.First(&b, 1)
	if b.SortingGrade != "TAMPERED" {
		t.Fatalf("重复 op 产生了二次副作用，sorting_grade = %q", b.SortingGrade)
	}

	var count int64
	db.Model(&model.EdgeOp{}).Count(&count)
	if count != 1 {
		t.Fatalf("edge_ops 行数 = %d, want 1", count)
	}
}

// base_rev 落后于中心版本时返回 superseded，且目标行字节不变。
func TestProcessBatch_Superseded(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", SortingGrade: "AAA", Rev: 5})
	svc := NewEdgeOpService(db)

	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|sorting.set|B1|3", EventType: "sorting.set", BizKey: "B1", BizRev: 3,
		Payload: mustJSON(t, map[string]any{"bobbin_code": "B1", "grade": "A"}),
	}})
	if res[0].Status != OpSuperseded {
		t.Fatalf("status = %q, want superseded", res[0].Status)
	}
	var b model.Bobbin
	db.First(&b, 1)
	if b.SortingGrade != "AAA" || b.Rev != 5 {
		t.Fatalf("superseded 不应改目标行: %+v", b)
	}
}

// 白名单外的字段（如 status / lot_id）不得被 payload 改写。
func TestProcessBatch_WhitelistOnly(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", Status: "in_process", LotID: 7, Rev: 0})
	svc := NewEdgeOpService(db)

	svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|sorting.set|B1|0", EventType: "sorting.set", BizKey: "B1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"bobbin_code": "B1", "grade": "AA",
			"status": "finished", "lot_id": 999, "code": "HACKED",
		}),
	}})
	var b model.Bobbin
	db.First(&b, 1)
	if b.Status != "in_process" || b.LotID != 7 || b.Code != "B1" {
		t.Fatalf("白名单外字段被改写: %+v", b)
	}
}

// 未知业务键返回 retryable，且不建行、不留 edge_ops。
func TestProcessBatch_UnknownBobbinRetryable(t *testing.T) {
	db := opTestDB(t)
	svc := NewEdgeOpService(db)

	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|sorting.set|NOPE|0", EventType: "sorting.set", BizKey: "NOPE", BizRev: 0,
		Payload: mustJSON(t, map[string]any{"bobbin_code": "NOPE", "grade": "AA"}),
	}})
	if res[0].Status != OpRetryable || !res[0].Retryable {
		t.Fatalf("results = %+v", res)
	}
	var bobCount, opCount int64
	db.Model(&model.Bobbin{}).Count(&bobCount)
	db.Model(&model.EdgeOp{}).Count(&opCount)
	if bobCount != 0 || opCount != 0 {
		t.Fatalf("不应建行: bobbin=%d edge_op=%d", bobCount, opCount)
	}
}

func TestProcessBatch_Weighing(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", LotID: lot.ID, SortingGrade: "AAA", Rev: 0})
	db.Create(&model.WeighingRule{LotID: &lot.ID, GradeCode: "AAA", MinWeight: 3.15, MaxWeight: 3.25})
	db.Create(&model.WeighingRule{LotID: &lot.ID, GradeCode: "AA", MinWeight: 3.10, MaxWeight: 3.30})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|weighing.set|B1|0", EventType: "weighing.set", BizKey: "B1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{"bobbin_code": "B1", "weight": 3.20}),
	}})
	if res[0].Status != OpApplied {
		t.Fatalf("results = %+v", res)
	}
	var b model.Bobbin
	db.First(&b, 1)
	if b.Weight == nil || *b.Weight != 3.20 || b.WeightGrade != "AAA" || b.FinalGrade != "AAA" {
		t.Fatalf("bobbin = %+v weight_grade=%s final=%s", b, b.WeightGrade, b.FinalGrade)
	}
	if b.Rev != 1 {
		t.Fatalf("rev = %d, want 1", b.Rev)
	}
}

func TestProcessBatch_WarehouseInOut(t *testing.T) {
	db := opTestDB(t)
	wh := model.Warehouse{Code: "WH1", Name: "一号库", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&wh)
	db.Create(&model.WarehouseSlot{WarehouseID: wh.ID, RowNo: 1, ColNo: 1, LayerNo: 1, Status: "empty"})
	db.Create(&model.Pallet{Code: "P1", Status: "created"})

	svc := NewEdgeOpService(db)
	in := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|warehouse.in|warehouse:WH1:1-1-1|0", EventType: "warehouse.in",
		BizKey: "warehouse:WH1:1-1-1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"warehouse_code": "WH1", "row": 1, "col": 1, "layer": 1,
			"occupant_type": "pallet", "occupant_code": "P1",
		}),
	}})
	if in[0].Status != OpApplied {
		t.Fatalf("inbound = %+v", in[0])
	}
	var slot model.WarehouseSlot
	db.Where("warehouse_id = ?", wh.ID).First(&slot)
	if slot.Status != "occupied" || slot.OccupantCode != "P1" || slot.OccupantID == nil || slot.Rev != 1 {
		t.Fatalf("slot after inbound = %+v", slot)
	}

	out := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|warehouse.out|warehouse:WH1:1-1-1|1", EventType: "warehouse.out",
		BizKey: "warehouse:WH1:1-1-1", BizRev: 1,
		Payload: mustJSON(t, map[string]any{"warehouse_code": "WH1", "row": 1, "col": 1, "layer": 1}),
	}})
	if out[0].Status != OpApplied {
		t.Fatalf("outbound = %+v", out[0])
	}
	db.First(&slot, slot.ID)
	if slot.Status != "empty" || slot.OccupantCode != "" || slot.Rev != 2 {
		t.Fatalf("slot after outbound = %+v", slot)
	}
}

// 库位状态冲突（已被占用）判 conflict，不再重复入库。
func TestProcessBatch_WarehouseConflict(t *testing.T) {
	db := opTestDB(t)
	wh := model.Warehouse{Code: "WH1", Rows: 1, Cols: 1, Layers: 1}
	db.Create(&wh)
	db.Create(&model.WarehouseSlot{WarehouseID: wh.ID, RowNo: 1, ColNo: 1, LayerNo: 1, Status: "occupied", Rev: 0})
	db.Create(&model.Pallet{Code: "P1", Status: "created"})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|warehouse.in|warehouse:WH1:1-1-1|0", EventType: "warehouse.in",
		BizKey: "warehouse:WH1:1-1-1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"warehouse_code": "WH1", "row": 1, "col": 1, "layer": 1,
			"occupant_type": "pallet", "occupant_code": "P1",
		}),
	}})
	if res[0].Status != OpConflict {
		t.Fatalf("status = %q, want conflict (%+v)", res[0].Status, res[0])
	}
	var op model.EdgeOp
	db.First(&op)
	if op.Status != OpConflict {
		t.Fatalf("edge_ops status = %q", op.Status)
	}
}

// 装车：中心按落筒自然键解析后新建料车，并把丝饼位置改为 trolley。
func TestProcessBatch_TrolleyLoad(t *testing.T) {
	db := opTestDB(t)
	line := model.ProductionLine{Code: "L01", StationType: "winding", Status: "running"}
	db.Create(&line)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	end := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	df := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &end, BobbinCount: 1}
	db.Create(&df)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", DoffingID: df.ID, LotID: lot.ID, CurrentPosition: "winder", PlaceInWinder: 1})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|trolley.load|trolley:7|123", EventType: "trolley.load",
		BizKey: "trolley:7", BizRev: 123,
		Payload: mustJSON(t, map[string]any{
			"number": 7, "rfid": "R7", "lot_code": "LOT1", "line_code": "L01",
			"doffings": []map[string]any{
				{"winder_name": "L01/W3/left", "doff_no": 5, "end_time": end.Format(time.RFC3339)},
			},
		}),
	}})
	if res[0].Status != OpApplied {
		t.Fatalf("results = %+v", res[0])
	}
	var tr model.Trolley
	if err := db.Where("number = ?", 7).First(&tr).Error; err != nil {
		t.Fatalf("trolley not created: %v", err)
	}
	var b model.Bobbin
	db.First(&b, 1)
	if b.CurrentPosition != "trolley" {
		t.Fatalf("bobbin position = %q, want trolley", b.CurrentPosition)
	}
}

// 同车号二次装车是现场常态：第二趟装车应叠加到同一辆车上，
// 而不是判冲突让操作工去中心手工处理。落筒合并、装载时间刷新，车仍然只有一辆。
func TestProcessBatch_TrolleyLoadAccumulates(t *testing.T) {
	db := opTestDB(t)
	line := model.ProductionLine{Code: "L01", StationType: "winding", Status: "running"}
	db.Create(&line)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	first := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	second := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	df1 := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &first, BobbinCount: 1}
	df2 := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 6, LotID: lot.ID, EndTime: &second, BobbinCount: 1}
	db.Create(&df1)
	db.Create(&df2)
	db.Create(&model.Bobbin{ID: 1, Code: "B1", DoffingID: df1.ID, LotID: lot.ID, CurrentPosition: "winder", PlaceInWinder: 1})
	db.Create(&model.Bobbin{ID: 2, Code: "B2", DoffingID: df2.ID, LotID: lot.ID, CurrentPosition: "winder", PlaceInWinder: 1})

	// 第一趟已经把 df1 装到 7 号车上
	idsJSON, _ := json.Marshal([]int64{df1.ID})
	if err := db.Create(&model.Trolley{Number: 7, RFID: "R7", LotID: &lot.ID, LineID: &line.ID,
		DoffingIDs: string(idsJSON), Status: "loaded"}).Error; err != nil {
		t.Fatalf("seed trolley: %v", err)
	}

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|trolley.load|trolley:7|124", EventType: "trolley.load",
		BizKey: "trolley:7", BizRev: 124,
		Payload: mustJSON(t, map[string]any{
			"number": 7, "rfid": "R7", "lot_code": "LOT1", "line_code": "L01",
			"doffings": []map[string]any{
				{"winder_name": "L01/W3/left", "doff_no": 6, "end_time": second.Format(time.RFC3339)},
			},
		}),
	}})
	if res[0].Status != OpApplied {
		t.Fatalf("同车号二次装车应叠加而不是冲突：%+v", res[0])
	}

	var trolleys []model.Trolley
	db.Where("number = ?", 7).Find(&trolleys)
	if len(trolleys) != 1 {
		t.Fatalf("同车号应有且仅有一辆车，实际 %d 辆", len(trolleys))
	}
	var merged []int64
	if err := json.Unmarshal([]byte(trolleys[0].DoffingIDs), &merged); err != nil {
		t.Fatalf("doffing_ids 解析失败: %v (%s)", err, trolleys[0].DoffingIDs)
	}
	if len(merged) != 2 {
		t.Fatalf("两趟落筒应合并为 2 个，实际 %v", merged)
	}
	if trolleys[0].LoadingTime.IsZero() {
		t.Fatal("二次装车应刷新 loading_time")
	}
	var b2 model.Bobbin
	db.First(&b2, 2)
	if b2.CurrentPosition != "trolley" {
		t.Fatalf("第二趟丝饼应上到车上，实际 %q", b2.CurrentPosition)
	}
}

// 不同车号但同一 RFID 也必须判冲突：判重 SQL 必须打到真实列名 rf_id。
//
// 旧实现写成 "rfid = ?"，而列名是 rf_id。SQLite 上该查询报错却不影响
// 后续语句（错误被忽略），于是判重静默失效、同一张卡被装到两辆车上；
// PostgreSQL 上更直接：语句报错即中止事务。
func TestProcessBatch_TrolleyConflictByRFID(t *testing.T) {
	db := opTestDB(t)
	line := model.ProductionLine{Code: "L01", StationType: "winding", Status: "running"}
	db.Create(&line)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	end := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	df := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &end, BobbinCount: 1}
	db.Create(&df)
	// 已有一辆 7 号车挂着 RFID R7
	db.Create(&model.Trolley{Number: 7, RFID: "R7", Status: "loaded"})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|trolley.load|trolley:8|124", EventType: "trolley.load",
		BizKey: "trolley:8", BizRev: 124,
		Payload: mustJSON(t, map[string]any{
			// 车号不同，但 RFID 与既有车相同
			"number": 8, "rfid": "R7", "lot_code": "LOT1", "line_code": "L01",
			"doffings": []map[string]any{
				{"winder_name": "L01/W3/left", "doff_no": 5, "end_time": end.Format(time.RFC3339)},
			},
		}),
	}})
	if res[0].Status != OpConflict {
		t.Fatalf("同 RFID 不同车号应判冲突，实际 status = %q result=%v", res[0].Status, res[0].Result)
	}

	var cnt int64
	db.Model(&model.Trolley{}).Where("number = ?", 8).Count(&cnt)
	if cnt != 0 {
		t.Fatalf("冲突时不得建车，实际建了 %d 辆", cnt)
	}
}

// 多辆无 RFID 的车必须共存：唯一索引不能把空串当成重复值。
//
// 模型里 RFID 是唯一索引且非空默认空串。现场多数车没有 RFID，
// 旧索引会让第二辆空卡车上报 23505（PostgreSQL）/ UNIQUE failed（SQLite）。
func TestProcessBatch_TrolleyNoRFIDAllowsMultiple(t *testing.T) {
	db := opTestDB(t)
	line := model.ProductionLine{Code: "L01", StationType: "winding", Status: "running"}
	db.Create(&line)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	// 种子里已有一辆空卡油车
	db.Create(&model.Trolley{Number: 101, Status: "loaded"})

	svc := NewEdgeOpService(db)
	for i, num := range []int{201, 202} {
		// 每辆车配一个独立的落筒与待装丝饼：装车只记录真正有可装锭的落筒。
		end := time.Date(2026, 11, 1, 8+i, 0, 0, 0, time.UTC)
		df := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5 + i,
			LotID: lot.ID, EndTime: &end, BobbinCount: 1}
		db.Create(&df)
		db.Create(&model.Bobbin{Code: fmt.Sprintf("W-%d", num), DoffingID: df.ID, LotID: lot.ID,
			CurrentPosition: "winder", PlaceInWinder: 1})

		res := svc.ProcessBatch("edge-1", []OpsInput{{
			OpKey:     fmt.Sprintf("edge-1|trolley.load|trolley:%d|%d", num, 200+i),
			EventType: "trolley.load",
			BizKey:    fmt.Sprintf("trolley:%d", num),
			BizRev:    int64(200 + i),
			Payload: mustJSON(t, map[string]any{
				"number": num, "rfid": "", "lot_code": "LOT1", "line_code": "L01",
				"doffings": []map[string]any{
					{"winder_name": "L01/W3/left", "doff_no": 5 + i, "end_time": end.Format(time.RFC3339)},
				},
			}),
		}})
		if res[0].Status != OpApplied {
			t.Fatalf("第 %d 辆空卡油车应成功，status=%q err=%s", num, res[0].Status, res[0].Error)
		}
	}
}

// 手工补录的栈板按业务编码挂到中心包装单，并累加进度。
// 边端自增 id 与中心不同域，payload 只能带编码。
func TestProcessBatch_PalletCompleteByOrderCode(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	code := "PK-edge-1-261130-0001"
	order := model.PackingOrder{Code: &code, LotID: lot.ID, GradeCode: "AA",
		TargetQuantity: 48, Status: "in_progress"}
	db.Create(&order)

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|pallet.complete|PLT-1|0", EventType: "pallet.complete",
		BizKey: "PLT-1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"pallet_code": "PLT-1", "lot_code": "LOT1", "grade_code": "AA",
			"bobbin_count": 12, "layers": 3, "total_weight": 37.5,
			"packing_order_code": code,
		}),
	}})
	if res[0].Status != OpApplied {
		t.Fatalf("results = %+v", res)
	}

	var p model.Pallet
	if err := db.Where("code = ?", "PLT-1").First(&p).Error; err != nil {
		t.Fatalf("栈板未落库: %v", err)
	}
	if p.PackingOrderID == nil || *p.PackingOrderID != order.ID {
		t.Fatalf("栈板归属 = %v, want %d", p.PackingOrderID, order.ID)
	}
	if p.TotalWeight == nil || *p.TotalWeight != 37.5 {
		t.Fatalf("重量 = %v", p.TotalWeight)
	}
	var reloaded model.PackingOrder
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("packed_quantity = %d, want 12", reloaded.PackedQuantity)
	}

	// 重复投递同一栈板：幂等回放，不重复累加。
	again := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|pallet.complete|PLT-1|0", EventType: "pallet.complete",
		BizKey: "PLT-1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"pallet_code": "PLT-1", "lot_code": "LOT1", "grade_code": "AA",
			"bobbin_count": 12, "layers": 3, "packing_order_code": code,
		}),
	}})
	if again[0].Status != OpApplied {
		t.Fatalf("replay = %+v", again)
	}
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("重放后 packed_quantity = %d, want 12", reloaded.PackedQuantity)
	}
}

// 手工落垛带 bobbin_codes：中心按 lot_id + code 解析成本地 id，
// 写 pallet_bobbins 并把丝饼置为 packed/pallet。
//
// 边端发了什么 code，中心就只能按 code 解析——两端的自增 id 不同域，
// 直接收 id 会把垛挂到别的锭上。
func TestProcessBatch_PalletCompleteResolvesBobbinCodes(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-1", Status: "active"}
	db.Create(&lot)
	db.Create(&model.Bobbin{ID: 11, Code: "B-PLT-1", LotID: lot.ID, CurrentPosition: "packing"})
	db.Create(&model.Bobbin{ID: 12, Code: "B-PLT-2", LotID: lot.ID, CurrentPosition: "packing"})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|pallet.complete|PLT-B1|0", EventType: "pallet.complete",
		BizKey: "PLT-B1", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"pallet_code": "PLT-B1", "lot_code": "LOT-PLT-1", "grade_code": "AA",
			"bobbin_count": 2, "layers": 1,
			"bobbin_codes": []string{"B-PLT-1", "B-PLT-2"},
		}),
	}})
	if res[0].Status != OpApplied {
		t.Fatalf("results = %+v", res)
	}

	var pallet model.Pallet
	if err := db.Where("code = ?", "PLT-B1").First(&pallet).Error; err != nil {
		t.Fatalf("栈板未落库: %v", err)
	}
	var links []model.PalletBobbin
	if err := db.Where("pallet_id = ?", pallet.ID).Order("bobbin_id").Find(&links).Error; err != nil {
		t.Fatalf("查关联失败: %v", err)
	}
	if len(links) != 2 || links[0].BobbinID != 11 || links[1].BobbinID != 12 {
		t.Fatalf("pallet_bobbins = %+v, want bobbin 11/12", links)
	}

	for _, id := range []int64{11, 12} {
		var b model.Bobbin
		db.First(&b, id)
		if b.Status != "packed" || b.CurrentPosition != "pallet" {
			t.Fatalf("bobbin %d = status %q position %q, want packed/pallet",
				id, b.Status, b.CurrentPosition)
		}
	}
}

// 有解析不到的 code 时只告警，不阻断落垛：一个脏编码不该让整垛实物记录丢失。
func TestProcessBatch_PalletCompleteUnknownCodeWarnsOnly(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-2", Status: "active"}
	db.Create(&lot)
	db.Create(&model.Bobbin{ID: 21, Code: "B-K1", LotID: lot.ID, CurrentPosition: "packing"})
	db.Create(&model.Bobbin{ID: 22, Code: "B-K2", LotID: lot.ID, CurrentPosition: "packing"})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|pallet.complete|PLT-B2|0", EventType: "pallet.complete",
		BizKey: "PLT-B2", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"pallet_code": "PLT-B2", "lot_code": "LOT-PLT-2", "grade_code": "AA",
			"bobbin_count": 3, "layers": 1,
			"bobbin_codes": []string{"B-K1", "B-K2", "B-GHOST"},
		}),
	}})
	if res[0].Status != OpApplied {
		t.Fatalf("未知 code 不应阻断落垛，results = %+v", res)
	}

	var pallet model.Pallet
	if err := db.Where("code = ?", "PLT-B2").First(&pallet).Error; err != nil {
		t.Fatalf("栈板未落库: %v", err)
	}
	var links int64
	db.Model(&model.PalletBobbin{}).Where("pallet_id = ?", pallet.ID).Count(&links)
	if links != 2 {
		t.Fatalf("pallet_bobbins 行数 = %d, want 2（只关联解析到的）", links)
	}
	var p2 model.PalletBobbin
	db.Where("pallet_id = ? AND bobbin_id = ?", pallet.ID, 22).First(&p2)
	if p2.ID == 0 {
		t.Fatalf("已知 code B-K2 未关联")
	}
}

// 同一批锭被第二垛再次上报时，已挂在别的栈板上的锭必须排除，
// 否则同一锭会出现在两块栈板上，追溯和库存都会错。
//
// 边端做了本地置位的正常情况下不会重复上行；这里是中心侧的第二道防线：
// 断网/重装/旧版本边端都可能送来重复的 code。
func TestProcessBatch_PalletCompleteSkipsBobbinsAlreadyOnPallet(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-9", Status: "active"}
	db.Create(&lot)
	b1 := model.Bobbin{Code: "B-DUP-1", LotID: lot.ID, CurrentPosition: "packing"}
	b2 := model.Bobbin{Code: "B-DUP-2", LotID: lot.ID, CurrentPosition: "packing"}
	db.Create(&b1)
	db.Create(&b2)

	svc := NewEdgeOpService(db)
	complete := func(opKey, palletCode string) OpOutcome {
		t.Helper()
		res := svc.ProcessBatch("edge-1", []OpsInput{{
			OpKey: opKey, EventType: "pallet.complete",
			BizKey: palletCode, BizRev: 0,
			Payload: mustJSON(t, map[string]any{
				"pallet_code": palletCode, "lot_code": "LOT-PLT-9", "grade_code": "AA",
				"bobbin_count": 2, "layers": 1,
				"bobbin_codes": []string{"B-DUP-1", "B-DUP-2"},
			}),
		}})
		if res[0].Status != OpApplied {
			t.Fatalf("%s results = %+v", palletCode, res)
		}
		return res[0]
	}
	complete("edge-1|pallet.complete|PLT-DUP-1|0", "PLT-DUP-1")
	complete("edge-1|pallet.complete|PLT-DUP-2|0", "PLT-DUP-2")

	var first, second model.Pallet
	db.Where("code = ?", "PLT-DUP-1").First(&first)
	db.Where("code = ?", "PLT-DUP-2").First(&second)
	var firstLinks int64
	db.Model(&model.PalletBobbin{}).Where("pallet_id = ?", first.ID).Count(&firstLinks)
	if firstLinks != 2 {
		t.Fatalf("第一垛关联数 = %d, want 2", firstLinks)
	}
	var secondLinks int64
	db.Model(&model.PalletBobbin{}).Where("pallet_id = ?", second.ID).Count(&secondLinks)
	if secondLinks != 0 {
		t.Fatalf("第二垛不应重复关联已上垛的锭，实际 %d 行", secondLinks)
	}
	// 锭仍归属第一垛：没有被第二垛"抢走"。
	for _, id := range []int64{b1.ID, b2.ID} {
		var link model.PalletBobbin
		if err := db.Where("bobbin_id = ?", id).First(&link).Error; err != nil {
			t.Fatalf("bobbin %d 失去关联: %v", id, err)
		}
		if link.PalletID != first.ID {
			t.Errorf("bobbin %d 关联到 pallet %d, want %d", id, link.PalletID, first.ID)
		}
	}
}

// processPackingCompleteTx 自身也要过滤已挂垛的锭：
// 它同时服务 PLC 事件通道与手工通道，未来新增入口不能依赖调用方先过滤。
func TestProcessPackingComplete_FiltersAlreadyAttachedBobbins(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-10", Status: "active"}
	db.Create(&lot)
	free := model.Bobbin{Code: "B-FREE", LotID: lot.ID, Status: "completed", CurrentPosition: "packing"}
	attached := model.Bobbin{Code: "B-TAKEN", LotID: lot.ID, Status: "completed", CurrentPosition: "packing"}
	db.Create(&free)
	db.Create(&attached)

	old := model.Pallet{Code: "PLT-OLD", LotID: lot.ID, Status: "created"}
	db.Create(&old)
	db.Create(&model.PalletBobbin{PalletID: old.ID, BobbinID: attached.ID, CreatedAt: time.Now()})

	pallet, err := NewOrderService(db).ProcessPackingComplete(PackingCompleteRequest{
		PalletCode: "PLT-NEW", LotID: lot.ID, GradeCode: "AA",
		BobbinCount: 2, Layers: 1, BobbinIDs: []int64{free.ID, attached.ID},
	})
	if err != nil {
		t.Fatalf("落垛失败: %v", err)
	}
	var links []model.PalletBobbin
	db.Where("pallet_id = ?", pallet.ID).Find(&links)
	if len(links) != 1 || links[0].BobbinID != free.ID {
		t.Fatalf("pallet_bobbins = %+v, want 只关联 free 锭", links)
	}
	// 已挂垛的锭不能被第二垛改写状态。
	var b model.Bobbin
	db.First(&b, attached.ID)
	if b.Status != "completed" || b.CurrentPosition != "packing" {
		t.Fatalf("已挂垛的锭被改写：status=%q position=%q", b.Status, b.CurrentPosition)
	}
}

// 包装单未到中心时必须 retryable：落垛 op 与建单 op 同队列、建单在前，
// 查不到说明建单还没送达。若此时按"无归属"落库，op 变 applied 后
// 同 op_key 重放只回放结果，这垛就永久失去归属，且没有补挂通道。
func TestProcessBatch_PalletCompleteUnknownOrderRetryable(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	svc := NewEdgeOpService(db)

	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|pallet.complete|PLT-9|0", EventType: "pallet.complete",
		BizKey: "PLT-9", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"pallet_code": "PLT-9", "lot_code": "LOT1", "grade_code": "A",
			"bobbin_count": 6, "layers": 2, "packing_order_code": "PK-missing",
		}),
	}})
	if res[0].Status != OpRetryable || !res[0].Retryable {
		t.Fatalf("results = %+v", res)
	}
	var palletCount, opCount int64
	db.Model(&model.Pallet{}).Count(&palletCount)
	db.Model(&model.EdgeOp{}).Count(&opCount)
	if palletCount != 0 || opCount != 0 {
		t.Fatalf("retryable 不应落库: pallet=%d edge_op=%d", palletCount, opCount)
	}
}

// 人工完成带 packed_quantity：中心按边端最终值补齐，不覆盖更大的已有计数。
func TestProcessBatch_PackingOrderCompleteCarriesQuantity(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	db.Create(&lot)
	code := "PK-edge-1-261130-0002"
	order := model.PackingOrder{Code: &code, LotID: lot.ID, GradeCode: "AA",
		TargetQuantity: 48, PackedQuantity: 0, Status: "in_progress"}
	db.Create(&order)

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|packing_order.complete|" + code + "|1", EventType: "packing_order.complete",
		BizKey: code, BizRev: 1,
		Payload: mustJSON(t, map[string]any{
			"code": code, "status": "completed", "packed_quantity": 36,
		}),
	}})
	if res[0].Status != OpApplied {
		t.Fatalf("results = %+v", res)
	}
	var reloaded model.PackingOrder
	db.First(&reloaded, order.ID)
	if reloaded.Status != "completed" || reloaded.PackedQuantity != 36 {
		t.Fatalf("order = %+v", reloaded)
	}
}

// 拣选单全链路：建单 → 开工 → 完成，全部只凭业务编码幂等落地。
//
// 边端自增 id 与中心不同域，payload 里一旦混入 id 就会改到别的单上；
// 重复投递必须回放 applied，而不是二次副作用。
func TestProcessBatch_PickingOrderLifecycle(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT-P", Status: "active"}
	db.Create(&lot)
	wh := model.Warehouse{Code: "WH-P", Name: "原料库"}
	db.Create(&wh)

	const code = "JK-edge-1-261130-0001"
	now := time.Now()
	svc := NewEdgeOpService(db)

	res := svc.ProcessBatch("edge-1", []OpsInput{
		{
			OpKey: "edge-1|picking_order.create|" + code + "|0", EventType: "picking_order.create",
			BizKey: code, BizRev: 0,
			Payload: mustJSON(t, map[string]any{
				"code": code, "lot_code": "LOT-P", "warehouse_code": "WH-P",
				"grade_code": "AA", "quantity": 12,
				"created_at": now.Format(time.RFC3339), "status": "pending",
			}),
		},
		{
			OpKey: "edge-1|picking_order.start|" + code + "|2", EventType: "picking_order.start",
			BizKey: code, BizRev: 2,
			Payload: mustJSON(t, map[string]any{"code": code, "started_at": now.Format(time.RFC3339)}),
		},
		{
			OpKey: "edge-1|picking_order.complete|" + code + "|1", EventType: "picking_order.complete",
			BizKey: code, BizRev: 1,
			Payload: mustJSON(t, map[string]any{"code": code, "completed_at": now.Format(time.RFC3339)}),
		},
	})
	for _, r := range res {
		if r.Status != OpApplied {
			t.Fatalf("op %s status=%q err=%s", r.OpKey, r.Status, r.Error)
		}
	}

	var order model.PickingOrder
	if err := db.Where("code = ?", code).First(&order).Error; err != nil {
		t.Fatalf("picking order 未落地: %v", err)
	}
	if order.Status != "completed" || order.CompletedAt == nil {
		t.Fatalf("order = %+v, want completed", order)
	}
	if order.LotID != lot.ID || order.WarehouseID != wh.ID || order.Quantity != 12 {
		t.Fatalf("业务键解析错误: %+v", order)
	}

	// 重复投递同一建单 op：回放 applied，不产生第二行。
	replay := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|picking_order.create|" + code + "|0", EventType: "picking_order.create",
		BizKey: code, BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"code": code, "lot_code": "LOT-P", "warehouse_code": "WH-P",
			"grade_code": "AA", "quantity": 12,
		}),
	}})
	if replay[0].Status != OpApplied {
		t.Fatalf("重复建单应回放 applied，实际 %+v", replay[0])
	}
	var n int64
	db.Model(&model.PickingOrder{}).Where("code = ?", code).Count(&n)
	if n != 1 {
		t.Fatalf("同一编码只允许一张单，实际 %d", n)
	}

	// 已完成后再来一条开工：终态不回退。
	lateStart := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|picking_order.start|" + code + "|3", EventType: "picking_order.start",
		BizKey: code, BizRev: 3,
		Payload: mustJSON(t, map[string]any{"code": code}),
	}})
	if lateStart[0].Status != OpApplied {
		t.Fatalf("晚到开工应回放 applied，实际 %+v", lateStart[0])
	}
	db.First(&order, order.ID)
	if order.Status != "completed" {
		t.Fatalf("完成是终态，晚到开工不得回退，实际 %q", order.Status)
	}
}

// 同一编码但字段不一致的建单判冲突：两端各建了一张单，不能静默取其一只。
func TestProcessBatch_PickingOrderCreateConflict(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT-P", Status: "active"}
	db.Create(&lot)
	code := "JK-edge-1-261130-0002"
	db.Create(&model.PickingOrder{Code: &code, LotID: lot.ID, GradeCode: "AA", Quantity: 12, Status: "pending"})

	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|picking_order.create|" + code + "|9", EventType: "picking_order.create",
		BizKey: code, BizRev: 9,
		Payload: mustJSON(t, map[string]any{
			"code": code, "lot_code": "LOT-P", "grade_code": "AA", "quantity": 99,
		}),
	}})
	if res[0].Status != OpConflict {
		t.Fatalf("同编码不同数量应判冲突，实际 %+v", res[0])
	}
}

// 批次未同步到中心时建单返回 retryable（不落 edge_ops），主数据到达后可重试。
func TestProcessBatch_PickingOrderCreateWaitsForLot(t *testing.T) {
	db := opTestDB(t)
	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{{
		OpKey: "edge-1|picking_order.create|JK-MISSING|0", EventType: "picking_order.create",
		BizKey: "JK-MISSING", BizRev: 0,
		Payload: mustJSON(t, map[string]any{
			"code": "JK-MISSING", "lot_code": "NOPE", "quantity": 1,
		}),
	}})
	if res[0].Status != OpRetryable || !res[0].Retryable {
		t.Fatalf("批次缺失应 retryable，实际 %+v", res[0])
	}
	var n int64
	db.Model(&model.EdgeOp{}).Where("op_key = ?", "edge-1|picking_order.create|JK-MISSING|0").Count(&n)
	if n != 0 {
		t.Fatalf("retryable 不应留下 edge_ops 占位，实际 %d 行", n)
	}
}
