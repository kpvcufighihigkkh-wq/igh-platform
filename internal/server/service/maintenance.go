package service

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
)

type MaintenanceService struct {
	db *gorm.DB
}

func NewMaintenanceService(db *gorm.DB) *MaintenanceService {
	return &MaintenanceService{db: db}
}

// --- Equipment ---

func (s *MaintenanceService) ListEquipment(eqType string) ([]model.Equipment, error) {
	var items []model.Equipment
	q := s.db.Model(&model.Equipment{})
	if eqType != "" {
		q = q.Where("type = ?", eqType)
	}
	err := q.Order("code").Find(&items).Error
	return items, err
}

func (s *MaintenanceService) CreateEquipment(eq *model.Equipment) error {
	return s.db.Create(eq).Error
}

func (s *MaintenanceService) IncrementCycle(code string) error {
	return s.db.Model(&model.Equipment{}).Where("code = ?", code).
		Update("total_cycles", gorm.Expr("total_cycles + 1")).Error
}

// IncrementCycleForDoffing 在落筒事件入库后累计对应卷绕机的运行圈数。
//
// 一次落筒就是该机位的一个生产周期，这是台账里唯一无需新硬件的真实数据源。
// 找不到对应设备时静默跳过（现场没建这类台账不该让落筒链路报错）。
func (s *MaintenanceService) IncrementCycleForDoffing(lineCode, winderName string) error {
	eq, err := s.resolveEquipmentForWinder(lineCode, winderName)
	if err != nil {
		return err
	}
	if eq == nil {
		return nil
	}
	// 圈数累加与计数型计划的到期判断放在同一事务里：
	// 分开做会出现"圈数涨了、计划没到期"的窗口，恰好跨过阈值的那一圈会漏掉。
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Equipment{}).Where("id = ?", eq.ID).
			Update("total_cycles", gorm.Expr("total_cycles + 1")).Error; err != nil {
			return err
		}
		var total int64
		if err := tx.Model(&model.Equipment{}).Where("id = ?", eq.ID).
			Pluck("total_cycles", &total).Error; err != nil {
			return err
		}
		return tx.Model(&model.MaintenancePlan{}).
			Where("equipment_id = ? AND trigger_type = ? AND counter_threshold IS NOT NULL AND next_due_at IS NULL AND ? - last_done_cycles >= counter_threshold",
				eq.ID, "counter", total).
			Update("next_due_at", time.Now()).Error
	})
}

// resolveEquipmentForWinder 按机位名找设备台账。
//
// 优先用台账上显式登记的 WinderName；没有登记时按历史编码约定回退：
// WDC-L01/W1/left → WDC-L01-1A（A=left，B=right）。回退只接受唯一命中，
// 以免两条设备因为编码相近被重复累加。
func (s *MaintenanceService) resolveEquipmentForWinder(lineCode, winderName string) (*model.Equipment, error) {
	winderName = strings.TrimSpace(winderName)
	if winderName == "" {
		return nil, nil
	}

	var eq model.Equipment
	q := s.db.Where("winder_name = ?", winderName)
	if lineCode != "" {
		q = q.Where("line_code = ?", lineCode)
	}
	if err := q.First(&eq).Error; err == nil {
		return &eq, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	code := legacyEquipmentCode(winderName)
	if code == "" {
		return nil, nil
	}
	q = s.db.Where("code = ?", code)
	if lineCode != "" {
		q = q.Where("line_code = ?", lineCode)
	}
	if err := q.First(&eq).Error; err == nil {
		return &eq, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	return nil, nil
}

// legacyEquipmentCode 按设备编码约定把机位名换成台账编码。
// 只处理带侧别的 "device/W<n>/<side>"：无侧别时无法判断是 A 还是 B。
func legacyEquipmentCode(winderName string) string {
	parts := strings.Split(winderName, "/")
	if len(parts) < 3 {
		return ""
	}
	side := parts[len(parts)-1]
	winderPart := parts[len(parts)-2]
	device := strings.Join(parts[:len(parts)-2], "/")

	var letter string
	switch strings.ToLower(side) {
	case "left", "a":
		letter = "A"
	case "right", "b":
		letter = "B"
	default:
		return ""
	}
	n, err := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(winderPart), "W"))
	if err != nil || n <= 0 {
		return ""
	}
	return fmt.Sprintf("%s-%d%s", device, n, letter)
}

// --- Plans ---

func (s *MaintenanceService) ListPlans(equipmentID int64) ([]model.MaintenancePlan, error) {
	var plans []model.MaintenancePlan
	q := s.db.Model(&model.MaintenancePlan{})
	if equipmentID > 0 {
		q = q.Where("equipment_id = ?", equipmentID)
	}
	err := q.Find(&plans).Error
	return plans, err
}

func (s *MaintenanceService) CreatePlan(plan *model.MaintenancePlan) error {
	if plan.TriggerType == "interval" && plan.IntervalHours != nil {
		due := time.Now().Add(time.Duration(*plan.IntervalHours) * time.Hour)
		plan.NextDueAt = &due
	}
	return s.db.Create(plan).Error
}

func (s *MaintenanceService) GetOverduePlans() ([]model.MaintenancePlan, error) {
	var plans []model.MaintenancePlan
	now := time.Now()
	err := s.db.Where("next_due_at IS NOT NULL AND next_due_at <= ?", now).Find(&plans).Error
	return plans, err
}

func (s *MaintenanceService) GetUpcomingPlans(withinHours int) ([]model.MaintenancePlan, error) {
	var plans []model.MaintenancePlan
	now := time.Now()
	deadline := now.Add(time.Duration(withinHours) * time.Hour)
	err := s.db.Where("next_due_at > ? AND next_due_at <= ?", now, deadline).Find(&plans).Error
	return plans, err
}

// --- Records ---

func (s *MaintenanceService) RecordMaintenance(planID *int64, equipmentID, operatorID int64, content string, durationMin *int) error {
	record := &model.MaintenanceRecord{
		PlanID:      planID,
		EquipmentID: equipmentID,
		OperatorID:  operatorID,
		Content:     content,
		DurationMin: durationMin,
		DoneAt:      time.Now(),
	}
	if err := s.db.Create(record).Error; err != nil {
		return err
	}
	// Update plan next_due_at
	if planID != nil {
		var plan model.MaintenancePlan
		if err := s.db.First(&plan, *planID).Error; err == nil {
			now := time.Now()
			switch {
			case plan.TriggerType == "interval" && plan.IntervalHours != nil:
				next := now.Add(time.Duration(*plan.IntervalHours) * time.Hour)
				// 写失败必须返回：保养记录已落库、但计划的"下次到期时间"没更新，
				// 计划会一直显示已逾期，现场按它做保养就会重复做。
				if err := s.db.Model(&plan).Updates(map[string]any{
					"last_done_at": now, "next_due_at": next,
				}).Error; err != nil {
					return fmt.Errorf("更新保养计划下次到期时间失败: %w", err)
				}
			case plan.TriggerType == "counter":
				// 计数型：把当前累计圈数记为基线，并清空到期时间；
				// 下次越过阈值时由 IncrementCycleForDoffing 重新置为到期。
				var total int64
				if err := s.db.Model(&model.Equipment{}).Where("id = ?", plan.EquipmentID).
					Pluck("total_cycles", &total).Error; err != nil {
					return fmt.Errorf("读取设备累计圈数失败: %w", err)
				}
				if err := s.db.Model(&plan).Updates(map[string]any{
					"last_done_at": now, "last_done_cycles": total, "next_due_at": nil,
				}).Error; err != nil {
					return fmt.Errorf("更新保养计划累计基线失败: %w", err)
				}
			}
		}
	}
	return nil
}

func (s *MaintenanceService) ListRecords(equipmentID int64, page, pageSize int) ([]model.MaintenanceRecord, int64, error) {
	var records []model.MaintenanceRecord
	var total int64
	q := s.db.Model(&model.MaintenanceRecord{})
	if equipmentID > 0 {
		q = q.Where("equipment_id = ?", equipmentID)
	}
	q.Count(&total)
	err := q.Order("done_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&records).Error
	return records, total, err
}
