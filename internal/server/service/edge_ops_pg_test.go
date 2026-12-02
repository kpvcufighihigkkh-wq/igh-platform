package service

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// pgTestDB 打开一条真实的 PostgreSQL 连接，用于验证在 SQLite 上
// 无法暴露的语义差异：语句报错会中止整个事务、唯一索引对空串的处理。
//
// 不设 IGH_TEST_PG_DSN 时跳过。测试会清空并重建相关表，因此只允许
// 指向一次性库（如 igh_verify_*），绝不能指向现场库。
func pgTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("IGH_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("未设置 IGH_TEST_PG_DSN，跳过 PostgreSQL 用例")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("连接 PostgreSQL 失败: %v", err)
	}
	if err := db.AutoMigrate(
		&model.Lot{}, &model.Bobbin{}, &model.WeighingRule{},
		&model.ProductionLine{}, &model.Doffing{}, &model.Trolley{},
		&model.Pallet{}, &model.Warehouse{}, &model.WarehouseSlot{},
		&model.PackingOrder{}, &model.EdgeOp{},
	); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	// 每个用例自己建数据，先清空避免相互干扰。
	for _, tbl := range []string{"edge_ops", "packing_orders", "trolleys", "bobbins", "doffings", "warehouse_slots", "warehouses", "pallets", "production_lines", "lots"} {
		db.Exec("DELETE FROM " + tbl)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		sqlDB.Close()
	})
	return db
}

// 装车判重必须打到真实列 rf_id。旧代码写 "rfid = ?"，PostgreSQL 会
// 报 column "rfid" does not exist 并中止整个事务，表现为该条永久 retryable。
func TestPG_TrolleyLoad_NoRFIDAndRFIDConflict(t *testing.T) {
	db := pgTestDB(t)
	line := model.ProductionLine{Code: "L01", StationType: "winding", Status: "running"}
	if err := db.Create(&line).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.Lot{Code: "LOT1", Status: "active"}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	df := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &end, BobbinCount: 1}
	if err := db.Create(&df).Error; err != nil {
		t.Fatal(err)
	}
	// 已有一辆空卡油车与一辆挂 R7 的车
	if err := db.Create(&model.Trolley{Number: 101, Status: "loaded"}).Error; err != nil {
		t.Fatalf("创建空卡油车失败（唯一索引应排除空值）: %v", err)
	}
	if err := db.Create(&model.Trolley{Number: 7, RFID: "R7", Status: "loaded"}).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewEdgeOpService(db)
	load := func(num int, rfid string, rev int64) OpOutcome {
		return svc.ProcessBatch("edge-pg", []OpsInput{{
			OpKey:     "edge-pg|trolley.load|trolley:" + strconv.Itoa(num) + "|" + strconv.FormatInt(rev, 10),
			EventType: "trolley.load",
			BizKey:    "trolley:" + strconv.Itoa(num),
			BizRev:    rev,
			Payload: mustJSON(t, map[string]any{
				"number": num, "rfid": rfid, "lot_code": "LOT1", "line_code": "L01",
				"doffings": []map[string]any{
					{"winder_name": "L01/W3/left", "doff_no": 5, "end_time": end.Format(time.RFC3339)},
				},
			}),
		}})[0]
	}

	// 1) 无 RFID 的新车：判重 SQL 不得报错，且应成功
	if r := load(201, "", 200); r.Status != OpApplied {
		t.Fatalf("空卡油车装车应成功，实际 status=%q err=%s", r.Status, r.Error)
	}
	// 2) 第二辆空卡油车：唯一索引已排除空串，应成功
	if r := load(202, "", 201); r.Status != OpApplied {
		t.Fatalf("第二辆空卡油车应成功，实际 status=%q err=%s", r.Status, r.Error)
	}
	// 3) 同 RFID 不同车号：判重必须命中
	if r := load(203, "R7", 202); r.Status != OpConflict {
		t.Fatalf("同 RFID 应判冲突，实际 status=%q err=%s", r.Status, r.Error)
	}

	var cnt int64
	db.Model(&model.Trolley{}).Where("number = ?", 203).Count(&cnt)
	if cnt != 0 {
		t.Fatalf("冲突时不得建车，实际建了 %d 辆", cnt)
	}
}

// 包装单存量的 code 为 NULL：PostgreSQL 的唯一索引必须允许多行 NULL，
// 否则已有订单在加列/建索引后就再也插不进去（第二张旧单直接 23505）。
func TestPG_PackingOrderCodeNullableUnique(t *testing.T) {
	db := pgTestDB(t)

	for i := 0; i < 3; i++ {
		legacy := model.PackingOrder{LotID: 1, GradeCode: "A", TargetQuantity: 10, Status: "completed"}
		if err := db.Create(&legacy).Error; err != nil {
			t.Fatalf("第 %d 张存量单插入失败（唯一索引不应约束 NULL）: %v", i+1, err)
		}
	}

	code := "PK-center-261130-0300"
	if err := db.Create(&model.PackingOrder{Code: &code, LotID: 1, TargetQuantity: 10}).Error; err != nil {
		t.Fatalf("首张带编码订单插入失败: %v", err)
	}
	dup := code
	if err := db.Create(&model.PackingOrder{Code: &dup, LotID: 1, TargetQuantity: 10}).Error; err == nil {
		t.Fatal("相同编码的第二行应被唯一索引拒绝")
	}
}

// 生产库的 packing_orders 没有 code 列：迁移必须能对已有行就地加列建索引，
// 而不是要求先清表。存量行保持 NULL，新增 NULL 行仍可写。
func TestPG_PackingOrderCodeMigrateLegacyTable(t *testing.T) {
	db := pgTestDB(t)
	db.Exec(`DROP TABLE IF EXISTS packing_orders`)
	if err := db.Exec(`CREATE TABLE packing_orders (
		id BIGSERIAL PRIMARY KEY,
		lot_id BIGINT, grade_code VARCHAR(8), target_quantity INTEGER,
		packed_quantity INTEGER DEFAULT 0, status VARCHAR(16), created_at TIMESTAMPTZ)`).Error; err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := db.Exec(`INSERT INTO packing_orders (lot_id, grade_code, target_quantity, status)
			VALUES (1, 'A', 10, 'completed')`).Error; err != nil {
			t.Fatalf("seed legacy row: %v", err)
		}
	}

	if err := db.AutoMigrate(&model.PackingOrder{}); err != nil {
		t.Fatalf("迁移存量表失败（唯一索引不应约束 NULL）: %v", err)
	}
	var nulls int64
	db.Model(&model.PackingOrder{}).Where("code IS NULL").Count(&nulls)
	if nulls != 3 {
		t.Fatalf("迁移后存量 NULL 行 = %d, want 3", nulls)
	}
	if err := db.Create(&model.PackingOrder{LotID: 1, TargetQuantity: 10}).Error; err != nil {
		t.Fatalf("迁移后新增 NULL 行失败: %v", err)
	}
}

// 补码查询用到 LIKE ... ESCAPE '\'，该语法在 PostgreSQL 与 SQLite 上的
// 转义规则不同。必须在真实 PG 上跑一次，确认能生成且不重号。
func TestPG_CreatePackingOrderGeneratesCode(t *testing.T) {
	db := pgTestDB(t)
	svc := NewOrderService(db)

	var codes []string
	for i := 0; i < 2; i++ {
		order := model.PackingOrder{LotID: 1, GradeCode: "AA", TargetQuantity: 10, Status: "pending"}
		if err := svc.CreatePackingOrder(&order); err != nil {
			t.Fatalf("第 %d 次补码失败: %v", i+1, err)
		}
		if order.Code == nil || !strings.HasPrefix(*order.Code, "PK-center-") {
			t.Fatalf("第 %d 次 code = %v", i+1, order.Code)
		}
		codes = append(codes, *order.Code)
	}
	if codes[0] == codes[1] {
		t.Fatalf("连续补码重复: %q", codes[0])
	}
}
