package database

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestEnsureIntegrationIndexes 确认索引语句在两种数据库上都能执行，
// 且重复启动幂等（IF NOT EXISTS）。
//
// 用 sqlite 跑语法与幂等；生产 PostgreSQL 的语法完全兼容
// CREATE INDEX IF NOT EXISTS，不需要为此单独起库。
func TestEnsureIntegrationIndexes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })

	if err := db.AutoMigrate(&model.Lot{}, &model.Bobbin{}, &model.Doffing{}, &model.Pallet{}); err != nil {
		t.Fatal(err)
	}
	// 连续两次：第二次必须不报错（重复启动场景）。
	if err := EnsureIntegrationIndexes(db); err != nil {
		t.Fatalf("第一次建索引失败: %v", err)
	}
	if err := EnsureIntegrationIndexes(db); err != nil {
		t.Fatalf("重复建索引应幂等: %v", err)
	}

	want := []string{
		"idx_lots_updated_id",
		"idx_bobbins_updated_id",
		"idx_doffings_created_id",
		"idx_pallets_created_id",
	}
	for _, name := range want {
		var count int64
		if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?", name).
			Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("索引 %s 不存在", name)
		}
	}
}
