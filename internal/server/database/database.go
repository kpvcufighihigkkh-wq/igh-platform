package database

import (
	"strings"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// Connect 建立数据库连接。
//
// 返回值里的 pool 用于 /health 展示主库信息，以及进程退出时关闭监控。
// 单地址部署时 pool 也会返回（监控循环不启动），调用方无需区分。
func Connect(cfg config.Database) (*gorm.DB, *FailoverPool, error) {
	pool, err := OpenFailover(cfg)
	if err != nil {
		return nil, nil, err
	}

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool.DB()}), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Warn),
	})
	if err != nil {
		_ = pool.Close()
		return nil, nil, err
	}

	return db, pool, nil
}

func AutoMigrate(db *gorm.DB) error {
	if err := db.AutoMigrate(
		&model.Role{},
		&model.User{},
		&model.EdgeNode{},
		&model.EdgeCommand{},
		&model.ProductionLine{},
		&model.Lot{},
		&model.LotWeight{},
		&model.LotGradeRange{},
		&model.Shift{},
		&model.Doffing{},
		&model.Bobbin{},
		&model.Trolley{},
		&model.Grade{},
		&model.Defect{},
		&model.WeighingRule{},
		&model.DyeTest{},
		&model.PickingOrder{},
		&model.PackingOrder{},
		&model.Pallet{},
		// 栈板-丝饼关联：没有它就不知道一垛里具体是哪些锭，追溯会断链
		&model.PalletBobbin{},
		&model.Warehouse{},
		&model.WarehouseSlot{},
		&model.ERPSyncQueue{},
		&model.Equipment{},
		&model.MaintenancePlan{},
		&model.MaintenanceRecord{},
		&model.Alarm{},
		&model.SystemSetting{},
		&model.StationBinding{},
		&model.ProductType{},
		&model.Vehicle{},
		&model.DictItem{},
		&model.EdgeNodeConfig{},
		&model.EdgeConfigTemplate{},
		&model.EdgeRelease{},
		&model.EdgeUpdateLog{},
		// 边端事件幂等表：以 (edge_id, event_id) 唯一约束保证"至少一次投递不产生重复业务"
		&model.EdgeEventRecord{},
		// 边端手工操作幂等表：以 (edge_id, op_key) 唯一约束保证同一次业务事实只应用一次
		&model.EdgeOp{},
	); err != nil {
		return err
	}
	if err := ensureDoffingUniqueIndex(db); err != nil {
		return err
	}
	return ensureTrolleyRFIDIndex(db)
}

// ensureTrolleyRFIDIndex 把 trolleys.rf_id 的唯一索引改为"仅非空值唯一"。
//
// 现场多数料车没有 RFID，模型里该列是 string、缺省写入空串。
// 旧的整列唯一索引会把多辆空卡油车当成重复，第二辆入库直接
// UNIQUE failed（PostgreSQL 23505），边端本地 SQLite 同样报错。
// 空串在业务上表示"未绑定卡"，不是同一个实体，不应参与唯一性判断。
//
// 已有库需要就地修正：读出索引定义，若还没有 WHERE 子句就删掉重建。
// 已是部分索引则跳过，避免每次启动都拿锁重建。
func ensureTrolleyRFIDIndex(db *gorm.DB) error {
	var ddl string
	switch db.Dialector.Name() {
	case "postgres":
		db.Raw(`SELECT COALESCE(indexdef, '') FROM pg_indexes
		          WHERE tablename = 'trolleys' AND indexname = 'idx_trolleys_rf_id'`).Scan(&ddl)
	default:
		db.Raw(`SELECT COALESCE(sql, '') FROM sqlite_master
		          WHERE type = 'index' AND name = 'idx_trolleys_rf_id'`).Scan(&ddl)
	}
	if strings.Contains(strings.ToUpper(ddl), "WHERE") {
		return nil // 已是部分索引
	}
	if ddl != "" {
		logger.L.Warnw("trolleys.rf_id 唯一索引未排除空值，正在重建")
		if err := db.Exec(`DROP INDEX IF EXISTS idx_trolleys_rf_id`).Error; err != nil {
			logger.L.Errorw("删除旧 idx_trolleys_rf_id 失败", "error", err)
			return nil
		}
	}
	if err := db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_trolleys_rf_id ON trolleys (rf_id) WHERE rf_id <> ''`,
	).Error; err != nil {
		logger.L.Errorw("重建 idx_trolleys_rf_id 失败", "error", err)
		return nil
	}
	return nil
}

// EnsureIntegrationIndexes 为对外增量 API 补复合索引。
//
// 只加索引、不加业务列/表：游标固定按 (水位, id) ASC 排序，
// 没有复合索引时 PostgreSQL 会对每页做一次全表排序，数据一多就明显变慢。
//
// lots/bobbins 的水位是 updated_at（会被更新推进），
// doffings/pallets 的水位是 created_at（当前代码只插入、无状态流转）。
// 后者若将来新增更新路径，必须改回 updated_at，否则增量会漏。
//
// 只在 integration.enabled=true 时调用：没开通的现场不需要多付
// 建索引的启动锁表成本。IF NOT EXISTS 保证重复启动安全。
func EnsureIntegrationIndexes(db *gorm.DB) error {
	stmts := []string{
		`CREATE INDEX IF NOT EXISTS idx_lots_updated_id ON lots (updated_at, id)`,
		`CREATE INDEX IF NOT EXISTS idx_bobbins_updated_id ON bobbins (updated_at, id)`,
		`CREATE INDEX IF NOT EXISTS idx_doffings_created_id ON doffings (created_at, id)`,
		`CREATE INDEX IF NOT EXISTS idx_pallets_created_id ON pallets (created_at, id)`,
	}
	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			logger.L.Errorw("创建集成 API 索引失败", "sql", stmt, "error", err)
			return err
		}
	}
	return nil
}

// ensureDoffingUniqueIndex 校正 uk_doffing，确保它包含 end_time。
//
// 为什么要单独做：GORM 的 AutoMigrate 只在索引不存在时创建，
// 已存在的索引即使列集合变了也不会改动。旧库导入的环境里
// uk_doffing 只有 (line_id, winder_name, doff_no, lot_id)，
// 新代码按含 end_time 的语义写入，于是：
//
//   - 落筒号循环（PLC 从 N 回到 1）后的第一次落筒会撞上旧记录
//   - ProcessDoffing 的 OnConflict{DoNothing} 把它当成重传跳过
//   - 这条落筒和它下面的全部丝锭都不会入库，而实物照常出垛
//
// 失败不阻断启动：索引重建在大表上有锁等待，生产环境里
// 让人先能登进来排查比直接起不来更重要，所以只记错误。
func ensureDoffingUniqueIndex(db *gorm.DB) error {
	var defs []string
	if err := db.Table("pg_indexes").
		Select("indexdef").
		Where("tablename = ? AND indexname = ?", "doffings", "uk_doffing").
		Pluck("indexdef", &defs).Error; err != nil {
		logger.L.Warnw("查询 uk_doffing 定义失败，跳过索引校正", "error", err)
		return nil
	}

	for _, d := range defs {
		if strings.Contains(d, "end_time") {
			return nil // 已是最新定义
		}
	}

	logger.L.Warnw("uk_doffing 缺少 end_time，正在重建索引（落筒号循环会丢数据）")
	if err := db.Exec(`DROP INDEX IF EXISTS uk_doffing`).Error; err != nil {
		logger.L.Errorw("删除旧 uk_doffing 失败", "error", err)
		return nil
	}
	if err := db.Exec(
		`CREATE UNIQUE INDEX uk_doffing ON doffings (line_id, winder_name, doff_no, lot_id, end_time)`,
	).Error; err != nil {
		logger.L.Errorw("重建 uk_doffing 失败", "error", err)
		return nil
	}
	logger.L.Info("uk_doffing 已重建为 5 列（含 end_time）")
	return nil
}
