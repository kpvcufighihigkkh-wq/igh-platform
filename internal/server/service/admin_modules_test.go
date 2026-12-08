package service

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func adminModulesTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:admin_modules_%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&model.SystemSetting{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// 模块开关必须能跨重启保留：没有记录时沿用配置文件，
// 有记录时以库为准，坏内容不阻断启动也不要悄悄改成全开/全关。
func TestLoadModuleOverrides(t *testing.T) {
	db := adminModulesTestDB(t)

	m := config.Modules{Winding: true, Quality: true}
	LoadModuleOverrides(db, &m)
	if !m.Winding || !m.Quality {
		t.Fatalf("无记录时应保持配置文件值，实际 %+v", m)
	}

	raw, _ := json.Marshal(config.Modules{Winding: false, Quality: true})
	if err := db.Create(&model.SystemSetting{
		Key: ModuleSettingKey, Value: string(raw), Category: "system",
	}).Error; err != nil {
		t.Fatalf("seed setting: %v", err)
	}
	LoadModuleOverrides(db, &m)
	if m.Winding {
		t.Fatalf("库里的开关应覆盖配置文件，实际 %+v", m)
	}
	if !m.Quality {
		t.Fatalf("未变的字段应保持，实际 %+v", m)
	}

	// 内容损坏：保留配置文件当前值，不能让服务带着空开关启动。
	db.Model(&model.SystemSetting{}).Where("key = ?", ModuleSettingKey).Update("value", "{broken")
	m.Winding = true
	LoadModuleOverrides(db, &m)
	if !m.Winding {
		t.Fatalf("坏内容应沿用配置文件值，实际 %+v", m)
	}
}

// HA 配置与模块开关同一条约定：库里保存后重启仍生效，坏内容沿用配置文件。
func TestLoadHAOverrides(t *testing.T) {
	db := adminModulesTestDB(t)

	h := config.HA{Mode: "standalone", VIP: "10.0.0.1"}
	LoadHAOverrides(db, &h)
	if h.Mode != "standalone" || h.VIP != "10.0.0.1" {
		t.Fatalf("无记录时应保持配置文件值，实际 %+v", h)
	}

	raw, _ := json.Marshal(config.HA{
		Mode: "active-standby", VIP: "10.0.0.100", Peer: "10.0.0.12", HeartbeatInterface: "eth1",
	})
	if err := db.Create(&model.SystemSetting{
		Key: HASettingKey, Value: string(raw), Category: "system",
	}).Error; err != nil {
		t.Fatalf("seed setting: %v", err)
	}
	LoadHAOverrides(db, &h)
	if h.Mode != "active-standby" || h.VIP != "10.0.0.100" || h.Peer != "10.0.0.12" {
		t.Fatalf("库里的 HA 配置应覆盖配置文件，实际 %+v", h)
	}

	db.Model(&model.SystemSetting{}).Where("key = ?", HASettingKey).Update("value", "{broken")
	h.Mode = "standalone"
	LoadHAOverrides(db, &h)
	if h.Mode != "standalone" {
		t.Fatalf("坏内容应沿用配置文件值，实际 %+v", h)
	}
}
