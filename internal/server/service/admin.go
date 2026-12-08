package service

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
)

// ModuleSettingKey 是功能模块开关在 system_settings 的键。
const ModuleSettingKey = "modules"

// HASettingKey 是高可用配置在 system_settings 的键。
const HASettingKey = "ha"

// LoadHAOverrides 用库里的 HA 配置覆盖配置文件值。
//
// 与模块开关同一套约定：管理端保存后必须重启仍生效，
// 否则现场改一次、重启一次就回退，配置页形同虚设。
func LoadHAOverrides(db *gorm.DB, ha *config.HA) {
	var s model.SystemSetting
	if err := db.Where("key = ?", HASettingKey).First(&s).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			logger.L.Warnw("读取 HA 配置失败，沿用配置文件", "error", err)
		}
		return
	}
	var saved config.HA
	if err := json.Unmarshal([]byte(s.Value), &saved); err != nil {
		logger.L.Warnw("HA 配置内容损坏，沿用配置文件", "value", s.Value, "error", err)
		return
	}
	*ha = saved
}

// LoadModuleOverrides 用库里的开关覆盖配置文件值。
//
// 只改进程内字段时，重启就回退 project.yaml，现场改一次还得再改一次。
// 没有记录或内容损坏时保留配置文件值：一条坏设置不该阻断服务启动，
// 但要留下告警让运维知道现场改动没生效。
func LoadModuleOverrides(db *gorm.DB, modules *config.Modules) {
	var s model.SystemSetting
	if err := db.Where("key = ?", ModuleSettingKey).First(&s).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			logger.L.Warnw("读取模块开关失败，沿用配置文件", "error", err)
		}
		return
	}
	var saved config.Modules
	if err := json.Unmarshal([]byte(s.Value), &saved); err != nil {
		logger.L.Warnw("模块开关键内容损坏，沿用配置文件", "value", s.Value, "error", err)
		return
	}
	*modules = saved
}

type AdminService struct {
	db *gorm.DB
}

func NewAdminService(db *gorm.DB) *AdminService {
	return &AdminService{db: db}
}

func (s *AdminService) ListSettings(category string) ([]model.SystemSetting, error) {
	var items []model.SystemSetting
	q := s.db.Model(&model.SystemSetting{})
	if category != "" {
		q = q.Where("category = ?", category)
	}
	err := q.Order("category, key").Find(&items).Error
	return items, err
}

// UpdateSettings 批量保存系统设置。
//
// 必须把写库错误返回：早期实现逐条 FirstOrCreate 却忽略每条的错误，
// 最后无条件 return nil。结果是"界面提示保存成功、实际一条都没写进去"，
// 现场改了 api_key / 厂编码这类关键项却以为生效了。
func (s *AdminService) UpdateSettings(settings []model.SystemSetting) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		for _, s2 := range settings {
			if err := tx.Where("key = ?", s2.Key).
				Assign(s2).FirstOrCreate(&model.SystemSetting{}).Error; err != nil {
				return fmt.Errorf("保存设置 %q 失败: %w", s2.Key, err)
			}
		}
		return nil
	})
}

func (s *AdminService) ListStationBindings() ([]model.StationBinding, error) {
	var items []model.StationBinding
	err := s.db.Find(&items).Error
	return items, err
}

func (s *AdminService) IdentifyStation(ip string) (*model.StationBinding, error) {
	var binding model.StationBinding
	err := s.db.Where("ip = ?", ip).First(&binding).Error
	if err != nil {
		return nil, err
	}
	return &binding, nil
}

func (s *AdminService) CreateStationBinding(b *model.StationBinding) error {
	return s.db.Create(b).Error
}

func (s *AdminService) DeleteStationBinding(id int64) error {
	return s.db.Delete(&model.StationBinding{}, id).Error
}

func (s *AdminService) UpdateStationBinding(b *model.StationBinding) error {
	return s.db.Save(b).Error
}

func (s *AdminService) ListProductionLines() ([]model.ProductionLine, error) {
	var items []model.ProductionLine
	err := s.db.Order("code").Find(&items).Error
	return items, err
}

func (s *AdminService) CreateProductionLine(l *model.ProductionLine) error {
	return s.db.Create(l).Error
}

func (s *AdminService) UpdateProductionLine(l *model.ProductionLine) error {
	return s.db.Save(l).Error
}

func (s *AdminService) DeleteProductionLine(id int64) error {
	return s.db.Delete(&model.ProductionLine{}, id).Error
}

func (s *AdminService) ListProductTypes() ([]model.ProductType, error) {
	var items []model.ProductType
	err := s.db.Order("code").Find(&items).Error
	return items, err
}

func (s *AdminService) CreateProductType(p *model.ProductType) error {
	return s.db.Create(p).Error
}

func (s *AdminService) UpdateProductType(p *model.ProductType) error {
	return s.db.Save(p).Error
}

func (s *AdminService) DeleteProductType(id int64) error {
	return s.db.Delete(&model.ProductType{}, id).Error
}

func (s *AdminService) ListDictItems(category string) ([]model.DictItem, error) {
	var items []model.DictItem
	q := s.db.Model(&model.DictItem{})
	if category != "" {
		q = q.Where("category = ?", category)
	}
	err := q.Order("category, sort, code").Find(&items).Error
	return items, err
}

func (s *AdminService) CreateDictItem(d *model.DictItem) error {
	return s.db.Create(d).Error
}

func (s *AdminService) UpdateDictItem(d *model.DictItem) error {
	return s.db.Save(d).Error
}

func (s *AdminService) DeleteDictItem(id int64) error {
	return s.db.Delete(&model.DictItem{}, id).Error
}
