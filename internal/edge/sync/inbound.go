package sync

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/igh-platform/igh-platform/internal/edge/handler"
	"github.com/igh-platform/igh-platform/internal/edge/plugin"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Inbound struct {
	transport *handler.Transport
	db        *gorm.DB
	spec      plugin.SyncSpec
	lastSync  map[string]*time.Time
}

func NewInbound(transport *handler.Transport, db *gorm.DB, spec plugin.SyncSpec) *Inbound {
	return &Inbound{
		transport: transport,
		db:        db,
		spec:      spec,
		lastSync:  make(map[string]*time.Time),
	}
}

func (in *Inbound) Pull() {
	for _, table := range in.spec.Inbound {
		since := in.lastSync[table.Endpoint]
		records, err := in.transport.Pull(table.Endpoint, since)
		if err != nil {
			logger.L.Warnw("pull failed", "endpoint", table.Endpoint, "error", err)
			continue
		}
		if len(records) == 0 {
			continue
		}

		if err := in.applyRecords(table, records); err != nil {
			logger.L.Errorw("apply records failed", "endpoint", table.Endpoint, "error", err)
			continue
		}

		now := time.Now()
		in.lastSync[table.Endpoint] = &now
		logger.L.Infow("pulled reference data", "endpoint", table.Endpoint, "count", len(records))
	}
}

func (in *Inbound) applyRecords(table plugin.SyncTable, records []json.RawMessage) error {
	switch table.Strategy {
	case "upsert":
		return in.upsertRecords(table, records)
	case "full_replace":
		return in.fullReplace(table, records)
	default:
		return fmt.Errorf("unknown inbound strategy: %s", table.Strategy)
	}
}

// revGuardedTables 是带"事实版本"的下行表。
//
// 这些行可能被边端本地手工操作改过（判级/称重/仓库出入库），且尚未上行。
// 若照旧 UpdateAll，中心那份旧数据会把现场刚做的结果抹掉。
// 规则：中心 rev < 本地 rev 时整行跳过（保留本地未上行的事实）；
// 其余情况照常覆盖（含派生列，派生列以中心重算结果为准）。
var revGuardedTables = map[string]bool{
	"bobbins":         true,
	"warehouse_slots": true,
}

func (in *Inbound) upsertRecords(table plugin.SyncTable, records []json.RawMessage) error {
	tableName := syncTableName(in.db, table.Model)
	return in.db.Transaction(func(tx *gorm.DB) error {
		for _, raw := range records {
			m := jsonToMap(raw)
			if revGuardedTables[tableName] {
				skip, err := skipStaleRow(tx, tableName, m)
				if err != nil {
					return err
				}
				if skip {
					continue
				}
			}
			result := tx.Model(table.Model).Clauses(clause.OnConflict{
				UpdateAll: true,
			}).Create(m)
			if result.Error != nil {
				return result.Error
			}
		}
		return nil
	})
}

// syncTableName 用 gorm 命名策略解析表名（含 TableName() 覆盖）。
func syncTableName(db *gorm.DB, model any) string {
	if db == nil {
		return ""
	}
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil || stmt.Schema == nil {
		return ""
	}
	return stmt.Schema.Table
}

// skipStaleRow 判断中心这一行是否落后于本地版本。
//
// 没有 id/rev（历史行或缺字段）时返回 false：宁可照常覆盖，也不因
// 缺少版本信息把下行整体卡死。
func skipStaleRow(tx *gorm.DB, table string, m map[string]any) (bool, error) {
	id, ok := toInt64(m["id"])
	if !ok {
		return false, nil
	}
	rev, ok := toInt64(m["rev"])
	if !ok {
		return false, nil
	}
	var local struct{ Rev int64 }
	err := tx.Table(table).Select("rev").Where("id = ?", id).Take(&local).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rev < local.Rev, nil
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

func (in *Inbound) fullReplace(table plugin.SyncTable, records []json.RawMessage) error {
	return in.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(table.Model).Error; err != nil {
			return err
		}
		for _, raw := range records {
			if err := tx.Model(table.Model).Create(jsonToMap(raw)).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func jsonToMap(raw json.RawMessage) map[string]any {
	var m map[string]any
	json.Unmarshal(raw, &m)
	return m
}
