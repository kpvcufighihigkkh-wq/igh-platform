package service

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/protocol"
	"gorm.io/gorm"
)

type WarehouseService struct {
	db *gorm.DB
}

func NewWarehouseService(db *gorm.DB) *WarehouseService {
	return &WarehouseService{db: db}
}

// --- Warehouses ---

func (s *WarehouseService) ListWarehouses() ([]model.Warehouse, error) {
	var whs []model.Warehouse
	err := s.db.Find(&whs).Error
	return whs, err
}

func (s *WarehouseService) GetWarehouse(id int64) (*model.Warehouse, error) {
	var wh model.Warehouse
	err := s.db.First(&wh, id).Error
	return &wh, err
}

func (s *WarehouseService) CreateWarehouse(wh *model.Warehouse) error {
	if err := s.db.Create(wh).Error; err != nil {
		return err
	}
	return s.initSlots(wh)
}

func (s *WarehouseService) initSlots(wh *model.Warehouse) error {
	var slots []model.WarehouseSlot
	for r := 1; r <= wh.Rows; r++ {
		for c := 1; c <= wh.Cols; c++ {
			for l := 1; l <= wh.Layers; l++ {
				slots = append(slots, model.WarehouseSlot{
					WarehouseID: wh.ID,
					RowNo:       r,
					ColNo:       c,
					LayerNo:     l,
					Status:      "empty",
					UpdatedAt:   time.Now(),
				})
			}
		}
	}
	return s.db.CreateInBatches(slots, 500).Error
}

// --- Slots ---

func (s *WarehouseService) GetSlots(warehouseID int64, status string) ([]model.WarehouseSlot, error) {
	var slots []model.WarehouseSlot
	q := s.db.Where("warehouse_id = ?", warehouseID)
	if status != "" {
		q = q.Where("status = ?", status)
	}
	err := q.Order("row_no, col_no, layer_no").Find(&slots).Error
	return slots, err
}

func (s *WarehouseService) GetSlotStats(warehouseID int64) (map[string]int, error) {
	type result struct {
		Status string
		Count  int
	}
	var results []result
	err := s.db.Model(&model.WarehouseSlot{}).
		Select("status, count(*) as count").
		Where("warehouse_id = ?", warehouseID).
		Group("status").Find(&results).Error
	if err != nil {
		return nil, err
	}
	stats := make(map[string]int)
	for _, r := range results {
		stats[r.Status] = r.Count
	}
	return stats, nil
}

// --- Inbound ---

// Inbound 入库一个库位。
//
// occupantCode 是占用物的业务编码（栈板编码 / 料车号），由边端现场手工操作
// 上报。它与 occupantID 同时落库：前者让跨端/人工核对有据可依，后者供本端
// 关联查询。rev 随事实变更 +1，用于避免下行拉取覆盖未上行的本地变更。
func (s *WarehouseService) Inbound(warehouseCode string, row, col, layer int, occupantType string, occupantID, lotID int64, occupantCode string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var slot model.WarehouseSlot
		err := tx.Joins("JOIN warehouses ON warehouses.id = warehouse_slots.warehouse_id").
			Where("warehouses.code = ? AND warehouse_slots.row_no = ? AND warehouse_slots.col_no = ? AND warehouse_slots.layer_no = ?",
				warehouseCode, row, col, layer).
			First(&slot).Error
		if err != nil {
			return fmt.Errorf("slot not found: %w", err)
		}
		if slot.Status != "empty" && slot.Status != "reserved" {
			return fmt.Errorf("slot %d-%d-%d is %s, cannot inbound", row, col, layer, slot.Status)
		}
		updates := map[string]any{
			"status":        "occupied",
			"occupant_type": occupantType,
			"occupant_id":   occupantID,
			"lot_id":        lotID,
			"updated_at":    time.Now(),
			"rev":           gorm.Expr("rev + 1"),
		}
		if occupantCode != "" {
			updates["occupant_code"] = occupantCode
		}
		return tx.Model(&slot).Updates(updates).Error
	})
}

// --- Outbound ---

func (s *WarehouseService) Outbound(warehouseCode string, row, col, layer int) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var slot model.WarehouseSlot
		err := tx.Joins("JOIN warehouses ON warehouses.id = warehouse_slots.warehouse_id").
			Where("warehouses.code = ? AND warehouse_slots.row_no = ? AND warehouse_slots.col_no = ? AND warehouse_slots.layer_no = ?",
				warehouseCode, row, col, layer).
			First(&slot).Error
		if err != nil {
			return fmt.Errorf("slot not found: %w", err)
		}
		if slot.Status != "occupied" {
			return fmt.Errorf("slot %d-%d-%d is %s, cannot outbound", row, col, layer, slot.Status)
		}
		return tx.Model(&slot).Updates(map[string]any{
			"status":        "empty",
			"occupant_type": "",
			"occupant_id":   nil,
			"occupant_code": "",
			"lot_id":        nil,
			"updated_at":    time.Now(),
			"rev":           gorm.Expr("rev + 1"),
		}).Error
	})
}

// --- Allocation (find empty slot) ---

func (s *WarehouseService) AllocateSlot(warehouseID int64) (*model.WarehouseSlot, error) {
	var slot model.WarehouseSlot
	err := s.db.Where("warehouse_id = ? AND status = ?", warehouseID, "empty").
		Order("layer_no, row_no, col_no").
		First(&slot).Error
	if err != nil {
		return nil, fmt.Errorf("no empty slot available")
	}
	// Reserve it
	s.db.Model(&slot).Updates(map[string]any{"status": "reserved", "updated_at": time.Now()})
	return &slot, nil
}

// --- Movements (read-only view) ---

// WarehouseMovement 是"近期出入库变动"的一行。
//
// 数据只读投影自 edge_events 的 warehouse_in / warehouse_out 事件，不新增流水表：
//   - 边端 PLC 识别到库位变化时已把事件上报，edge_events 是当前唯一真实流水；
//   - 工位"手动入库/出库"直接改库位表，不发事件，所以不会出现在这里；
//   - edge_events 由归档策略保留（默认 30 天），不是永久台账。
//
// 要覆盖手动操作并永久留存，需新建 warehouse_movements 表并在所有写路径落库，
// 那是新增写路径，另立项。
type WarehouseMovement struct {
	ID            int64     `json:"id"`
	EventID       string    `json:"event_id"`
	EdgeID        string    `json:"edge_id"`
	Direction     string    `json:"direction"` // in / out
	EventType     string    `json:"event_type"`
	OccurredAt    time.Time `json:"occurred_at"`
	WarehouseCode string    `json:"warehouse_code"`
	Row           int       `json:"row,omitempty"`
	Col           int       `json:"col,omitempty"`
	Layer         int       `json:"layer,omitempty"`
	OccupantType  string    `json:"occupant_type,omitempty"`
	OccupantID    *int64    `json:"occupant_id,omitempty"`
	LotID         *int64    `json:"lot_id,omitempty"`
	Status        string    `json:"status"`
}

// movementPayload 对应边端 warehouse controller 上报的 payload 结构。
// 用结构体而不是 map[string]any 逐字段断言：后者类型不符时会静默变成零值。
type movementPayload struct {
	WarehouseCode string `json:"warehouse_code"`
	Slot          struct {
		Row   int `json:"row"`
		Col   int `json:"col"`
		Layer int `json:"layer"`
	} `json:"slot"`
	OccupantType string `json:"occupant_type"`
	OccupantID   *int64 `json:"occupant_id"`
	LotID        *int64 `json:"lot_id"`
}

// ListMovements 返回某仓库最近的 PLC 触发出入库事件（新→旧）。
func (s *WarehouseService) ListMovements(warehouseID int64, limit int) ([]WarehouseMovement, error) {
	wh, err := s.GetWarehouse(warehouseID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	// payload 是 text 列。审计建议的 payload::jsonb->> 只在 Postgres 成立，
	// 而 service 单测跑的是 sqlite；这里按事件类型多取一批，再在 Go 里按
	// warehouse_code 过滤，两种方言行为一致。fetch 设上限，避免慢库拖住页面。
	fetch := limit * 20
	if fetch > 2000 {
		fetch = 2000
	}
	var records []model.EdgeEventRecord
	if err := s.db.
		Where("event_type IN ?", []string{protocol.EventWarehouseIn, protocol.EventWarehouseOut}).
		Order("occurred_at DESC, id DESC").
		Limit(fetch).
		Find(&records).Error; err != nil {
		return nil, err
	}

	movements := make([]WarehouseMovement, 0, limit)
	for _, rec := range records {
		var p movementPayload
		if err := json.Unmarshal([]byte(rec.Payload), &p); err != nil {
			// 解析不了的旧数据直接跳过：宁可少一行，也不能展示错库位。
			continue
		}
		if p.WarehouseCode != wh.Code {
			continue
		}
		direction := "in"
		if rec.EventType == protocol.EventWarehouseOut {
			direction = "out"
		}
		movements = append(movements, WarehouseMovement{
			ID:            rec.ID,
			EventID:       rec.EventID,
			EdgeID:        rec.EdgeID,
			Direction:     direction,
			EventType:     rec.EventType,
			OccurredAt:    rec.OccurredAt,
			WarehouseCode: p.WarehouseCode,
			Row:           p.Slot.Row,
			Col:           p.Slot.Col,
			Layer:         p.Slot.Layer,
			OccupantType:  p.OccupantType,
			OccupantID:    p.OccupantID,
			LotID:         p.LotID,
			Status:        rec.Status,
		})
		if len(movements) >= limit {
			break
		}
	}
	return movements, nil
}
