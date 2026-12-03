package service

import (
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func edgeHeartbeatTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:edge_heartbeat_%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&model.EdgeNode{}, &model.EdgeCommand{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// 心跳要记录边端上报的"已生效"配置版本：中心版本可能更大（已下发未应用），
// 只有边端上报的这一列能回答"配置到底生效了没有"。
func TestHeartbeat_RecordsAppliedConfigVersion(t *testing.T) {
	db := edgeHeartbeatTestDB(t)
	if err := db.Create(&model.EdgeNode{Code: "edge-1", Name: "一号边端", Status: "offline"}).Error; err != nil {
		t.Fatalf("seed node: %v", err)
	}
	svc := NewEdgeService(db)

	if _, err := svc.Heartbeat(types.HeartbeatRequest{EdgeID: "edge-1", ConfigVersion: "7"}, "127.0.0.1"); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	var n model.EdgeNode
	if err := db.Where("code = ?", "edge-1").First(&n).Error; err != nil {
		t.Fatalf("reload node: %v", err)
	}
	if n.ConfigVersion != "7" {
		t.Fatalf("config_version = %q, want 7", n.ConfigVersion)
	}

	// 旧版边端不上报版本（空串）时，不能把已知值清空。
	if _, err := svc.Heartbeat(types.HeartbeatRequest{EdgeID: "edge-1", ConfigVersion: ""}, "127.0.0.1"); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	db.Where("code = ?", "edge-1").First(&n)
	if n.ConfigVersion != "7" {
		t.Fatalf("空版本不应清空已上报值，实际 %q", n.ConfigVersion)
	}
}
