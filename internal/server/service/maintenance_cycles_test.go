package service

import (
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func maintenanceTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:maint_%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&model.Equipment{}, &model.MaintenancePlan{}, &model.MaintenanceRecord{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func seedWinder(t *testing.T, db *gorm.DB, code, lineCode, winderName string) model.Equipment {
	t.Helper()
	eq := model.Equipment{
		Code: code, Name: code, Type: "winder", StationType: "winding",
		LineCode: lineCode, Status: "running", WinderName: winderName,
	}
	if err := db.Create(&eq).Error; err != nil {
		t.Fatalf("seed equipment: %v", err)
	}
	return eq
}

func cycleCount(t *testing.T, db *gorm.DB, id int64) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&model.Equipment{}).Where("id = ?", id).Pluck("total_cycles", &n).Error; err != nil {
		t.Fatalf("read cycles: %v", err)
	}
	return n
}

// 落筒一次累计一圈；显式登记的 WinderName 优先命中。
func TestIncrementCycleForDoffing_ByWinderName(t *testing.T) {
	db := maintenanceTestDB(t)
	eq := seedWinder(t, db, "WDC-L01-1A", "L01", "WDC-L01/W1/left")
	svc := NewMaintenanceService(db)

	for i := 1; i <= 2; i++ {
		if err := svc.IncrementCycleForDoffing("L01", "WDC-L01/W1/left"); err != nil {
			t.Fatalf("increment: %v", err)
		}
		if got := cycleCount(t, db, eq.ID); got != int64(i) {
			t.Fatalf("第 %d 次后累计 = %d", i, got)
		}
	}

	// 其他机位不串号
	if err := svc.IncrementCycleForDoffing("L01", "WDC-L01/W2/left"); err != nil {
		t.Fatalf("increment other: %v", err)
	}
	if got := cycleCount(t, db, eq.ID); got != 2 {
		t.Fatalf("其他机位不应累加到本机，got %d", got)
	}
}

// 台账未登记 WinderName 时按编码约定回退：device/W1/left → device-1A。
func TestIncrementCycleForDoffing_LegacyCodeFallback(t *testing.T) {
	db := maintenanceTestDB(t)
	eq := seedWinder(t, db, "WDC-L02-1A", "L02", "") // 未登记机位名
	svc := NewMaintenanceService(db)

	if err := svc.IncrementCycleForDoffing("L02", "WDC-L02/W1/left"); err != nil {
		t.Fatalf("increment: %v", err)
	}
	if got := cycleCount(t, db, eq.ID); got != 1 {
		t.Fatalf("回退匹配后累计 = %d, want 1", got)
	}

	// 侧别不同不命中
	if err := svc.IncrementCycleForDoffing("L02", "WDC-L02/W1/right"); err != nil {
		t.Fatalf("increment right: %v", err)
	}
	if got := cycleCount(t, db, eq.ID); got != 1 {
		t.Fatalf("右侧不应累加到 A 侧，got %d", got)
	}
}

// 找不到设备时静默跳过：现场没建台账不该让落筒链路报错。
func TestIncrementCycleForDoffing_UnknownWinderIsNoop(t *testing.T) {
	db := maintenanceTestDB(t)
	svc := NewMaintenanceService(db)
	if err := svc.IncrementCycleForDoffing("L99", "unknown/W1/left"); err != nil {
		t.Fatalf("未知机位应静默跳过: %v", err)
	}
	if err := svc.IncrementCycleForDoffing("L99", ""); err != nil {
		t.Fatalf("空机位应静默跳过: %v", err)
	}
}

// 计数型计划在越过阈值的那一圈置为到期，之后不会重复触发；
// 执行一次保养后基线重置，再跑满阈值才再次到期。
func TestCounterPlan_DueAtThresholdAndReset(t *testing.T) {
	db := maintenanceTestDB(t)
	eq := seedWinder(t, db, "WDC-L01-1A", "L01", "WDC-L01/W1/left")

	threshold := int64(2)
	plan := model.MaintenancePlan{
		EquipmentID: eq.ID, Name: "定期润滑", TriggerType: "counter",
		CounterThreshold: &threshold,
	}
	if err := db.Create(&plan).Error; err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	svc := NewMaintenanceService(db)

	readDue := func() bool {
		var p model.MaintenancePlan
		if err := db.First(&p, plan.ID).Error; err != nil {
			t.Fatalf("read plan: %v", err)
		}
		return p.NextDueAt != nil
	}

	if err := svc.IncrementCycleForDoffing("L01", "WDC-L01/W1/left"); err != nil {
		t.Fatal(err)
	}
	if readDue() {
		t.Fatal("1 圈未到阈值，不应到期")
	}

	if err := svc.IncrementCycleForDoffing("L01", "WDC-L01/W1/left"); err != nil {
		t.Fatal(err)
	}
	if !readDue() {
		t.Fatal("第 2 圈应到期")
	}

	// 执行保养：基线记为当前圈数、清空到期时间
	planID := plan.ID
	if err := svc.RecordMaintenance(&planID, eq.ID, 1, "润滑完成", nil); err != nil {
		t.Fatalf("record maintenance: %v", err)
	}
	var after model.MaintenancePlan
	if err := db.First(&after, plan.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.NextDueAt != nil {
		t.Fatal("保养后应清空到期时间")
	}
	if after.LastDoneCycles != 2 {
		t.Fatalf("保养基线 = %d, want 2", after.LastDoneCycles)
	}

	// 再跑 1 圈仍未到阈值；第 2 圈再次到期
	if err := svc.IncrementCycleForDoffing("L01", "WDC-L01/W1/left"); err != nil {
		t.Fatal(err)
	}
	if readDue() {
		t.Fatal("保养后第 1 圈不应到期")
	}
	if err := svc.IncrementCycleForDoffing("L01", "WDC-L01/W1/left"); err != nil {
		t.Fatal(err)
	}
	if !readDue() {
		t.Fatal("保养后第 2 圈应再次到期")
	}
}
