package service

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
)

func alarmTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.Alarm{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	return db
}

// 边端重启后会把仍然存在的异常重新上报；同一条告警未解决前不能堆出重复行。
func TestProcessAlarmEvent_DedupesActiveAlarm(t *testing.T) {
	svc := NewAlarmService(alarmTestDB(t))

	first, err := svc.ProcessAlarmEvent("plc", "winder-L01", "ALM-01", "urgent", "卡丝", "")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := svc.ProcessAlarmEvent("plc", "winder-L01", "ALM-01", "urgent", "卡丝", "")
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("重复上报应复用已有告警：first=%d second=%d", first.ID, second.ID)
	}

	var count int64
	svc.db.Model(&model.Alarm{}).Count(&count)
	if count != 1 {
		t.Fatalf("alarm rows = %d, want 1", count)
	}
}

// 解决之后再次上报是新的故障，必须新建一条。
func TestProcessAlarmEvent_CreatesAfterResolve(t *testing.T) {
	svc := NewAlarmService(alarmTestDB(t))

	first, err := svc.ProcessAlarmEvent("plc", "winder-L01", "ALM-01", "normal", "卡丝", "")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := svc.ProcessAlarmResolved("ALM-01", "winder-L01"); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	second, err := svc.ProcessAlarmEvent("plc", "winder-L01", "ALM-01", "normal", "又卡丝", "")
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.ID == first.ID {
		t.Fatal("已解决的告警再次出现时应新建记录")
	}
}

// 同一编码在不同设备上是不同故障，不能互相复用。
func TestProcessAlarmEvent_DistinguishesSource(t *testing.T) {
	svc := NewAlarmService(alarmTestDB(t))

	a, _ := svc.ProcessAlarmEvent("plc", "winder-L01", "ALM-01", "normal", "", "")
	b, err := svc.ProcessAlarmEvent("plc", "winder-L02", "ALM-01", "normal", "", "")
	if err != nil {
		t.Fatalf("second device: %v", err)
	}
	if b.ID == a.ID {
		t.Fatal("不同设备的同名编码应各自记录")
	}
}
