package service

import (
	"os"
	"strconv"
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
		&model.EdgeOp{},
	); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	// 每个用例自己建数据，先清空避免相互干扰。
	for _, tbl := range []string{"edge_ops", "trolleys", "bobbins", "doffings", "warehouse_slots", "warehouses", "pallets", "production_lines", "lots"} {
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
