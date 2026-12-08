package service

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
)

type QualityService struct {
	db *gorm.DB
}

func NewQualityService(db *gorm.DB) *QualityService {
	return &QualityService{db: db}
}

// --- Sorting ---

func (s *QualityService) SetSortingGrade(bobbinID int64, grade string, defectCode string) error {
	updates := map[string]any{
		"sorting_grade":    grade,
		"current_position": "sorting",
		"updated_at":       time.Now(),
	}
	if defectCode != "" {
		updates["defect_code"] = defectCode
	}
	err := s.db.Model(&model.Bobbin{}).Where("id = ?", bobbinID).Updates(updates).Error
	if err != nil {
		return err
	}
	return s.computeFinalGrade(bobbinID)
}

// --- Weighing ---

func (s *QualityService) SetWeighingResult(bobbinID int64, weight float64) error {
	// Determine weight grade from rules
	var bobbin model.Bobbin
	if err := s.db.First(&bobbin, bobbinID).Error; err != nil {
		return err
	}

	weightGrade := s.evaluateWeightGrade(bobbin.LotID, weight)

	err := s.db.Model(&model.Bobbin{}).Where("id = ?", bobbinID).Updates(map[string]any{
		"weight":       weight,
		"weight_grade": weightGrade,
		"updated_at":   time.Now(),
	}).Error
	if err != nil {
		return err
	}
	return s.computeFinalGrade(bobbinID)
}

// EvaluateWeightGrade 导出给边端操作上行复用同一套定等规则。
//
// 权重等级只由中心按 weighing_rules 计算：边端本地算的值只用于显示，
// 不能作为权威——规则改过之后边端可能仍是旧版本。
func (s *QualityService) EvaluateWeightGrade(lotID int64, weight float64) string {
	return s.evaluateWeightGrade(lotID, weight)
}

// RecomputeFinalGrade 导出给边端操作上行使用：事实列写完后按
// sorting/weight/vision 的最差等级重算 final_grade。
func (s *QualityService) RecomputeFinalGrade(bobbinID int64) error {
	return s.computeFinalGrade(bobbinID)
}

// evaluateWeightGrade 按称重规则给丝饼定等。
//
// 规则语义是「区间对应等级」：重量落在哪条区间，就取那条区间的等级。
// 同一批次常配多条嵌套窗口（AAA 3.15-3.25、AA 3.10-3.30、A1 3.00-3.40），
// 必须由窄到宽匹配，否则宽窗口会把窄窗口架空；全部区间之外判最低等级 A
// （次品），不能返回 pass——出规格的丝饼绝不能当良品放行。
//
// 批次规则优先；该批次没有规则时回退全局规则（lot_id IS NULL）。
// 旧实现语义相反：重量越出某条区间才取该规则等级，种子数据里 3.35kg
// 会被第一条 AAA 规则判成 AAA，3.20kg 反而判 pass。
func (s *QualityService) evaluateWeightGrade(lotID int64, weight float64) string {
	var rules []model.WeighingRule
	if err := s.db.Where("lot_id = ?", lotID).Find(&rules).Error; err != nil || len(rules) == 0 {
		var global []model.WeighingRule
		if err := s.db.Where("lot_id IS NULL").Find(&global).Error; err != nil {
			return "pass"
		}
		rules = global
	}
	return matchWeightGrade(rules, weight)
}

// matchWeightGrade 在给定规则中按区间匹配等级。
//
// 排序键：区间宽度升序（越窄越严、等级越高），同宽时等级更好者优先，
// 保证结果不依赖数据库返回顺序。无规则时返回 pass（没有标准就不判次品）。
func matchWeightGrade(rules []model.WeighingRule, weight float64) string {
	if len(rules) == 0 {
		return "pass"
	}
	sorted := make([]model.WeighingRule, len(rules))
	copy(sorted, rules)
	rankOf := func(code string) int {
		if r, ok := gradeRank[code]; ok {
			return r
		}
		return len(gradeRank) + 1
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		wi := sorted[i].MaxWeight - sorted[i].MinWeight
		wj := sorted[j].MaxWeight - sorted[j].MinWeight
		if wi != wj {
			return wi < wj
		}
		return rankOf(sorted[i].GradeCode) < rankOf(sorted[j].GradeCode)
	})
	for _, r := range sorted {
		if weight >= r.MinWeight && weight <= r.MaxWeight {
			return r.GradeCode
		}
	}
	return "A"
}

// --- Vision ---

func (s *QualityService) SetVisionResult(bobbinID int64, grade, defectType string, confidence float64, imageURL string) error {
	err := s.db.Model(&model.Bobbin{}).Where("id = ?", bobbinID).Updates(map[string]any{
		"vision_grade":      grade,
		"vision_defect":     defectType,
		"vision_confidence": confidence,
		"vision_image_url":  imageURL,
		"updated_at":        time.Now(),
	}).Error
	if err != nil {
		return err
	}
	return s.computeFinalGrade(bobbinID)
}

// --- Final Grade ---

func (s *QualityService) computeFinalGrade(bobbinID int64) error {
	return computeFinalGradeWith(s.db, bobbinID)
}

// computeFinalGradeWith 在给定连接（可能是事务）上重算最终等级。
func computeFinalGradeWith(db *gorm.DB, bobbinID int64) error {
	var bobbin model.Bobbin
	if err := db.First(&bobbin, bobbinID).Error; err != nil {
		return err
	}

	// Final grade = worst of (sorting, weight, vision, dye)
	final := bestGrade()
	if bobbin.SortingGrade != "" {
		final = worstGrade(final, bobbin.SortingGrade)
	}
	if bobbin.WeightGrade != "" && bobbin.WeightGrade != "pass" {
		final = worstGrade(final, bobbin.WeightGrade)
	}
	if bobbin.VisionGrade != "" {
		final = worstGrade(final, bobbin.VisionGrade)
	}
	if bobbin.DyeGrade != "" {
		final = worstGrade(final, bobbin.DyeGrade)
	}

	if final == bestGrade() && bobbin.SortingGrade == "" {
		return nil // Not enough data yet
	}

	return db.Model(&model.Bobbin{}).Where("id = ?", bobbinID).
		Update("final_grade", final).Error
}

// --- Dye test ---

// DyeTestInput 是一条染判记录的录入参数。
type DyeTestInput struct {
	LotID      int64
	SampleCode string
	GradeCode  string
	DefectCode string
	Operator   string
	TestedAt   time.Time
	Remark     string
}

// CreateDyeTest 记录一次批次级染判，并把判定等级回写到该批次未打包的丝锭。
//
// 返回回写的丝锭数，便于页面直接提示"已降等 N 锭"。
//
// 已打包（status=packed）的丝锭不改：它们已经离开分拣/包装环节，
// 静默改历史等级会让已出库的产品与追溯记录对不上。等级代码必须在
// 等级表中存在——它是降等依据，不接受未定义值。
func (s *QualityService) CreateDyeTest(in DyeTestInput) (*model.DyeTest, int64, error) {
	if in.GradeCode == "" {
		return nil, 0, fmt.Errorf("染判等级不能为空")
	}
	var grade model.Grade
	if err := s.db.Where("code = ?", in.GradeCode).First(&grade).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, fmt.Errorf("等级 %s 未在等级表中定义", in.GradeCode)
		}
		return nil, 0, err
	}

	now := time.Now()
	if in.TestedAt.IsZero() {
		in.TestedAt = now
	}

	var record model.DyeTest
	var applied int64
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var lot model.Lot
		if err := tx.First(&lot, in.LotID).Error; err != nil {
			return fmt.Errorf("批次不存在（lot_id=%d）: %w", in.LotID, err)
		}
		record = model.DyeTest{
			LotID:      lot.ID,
			LotCode:    lot.Code,
			SampleCode: in.SampleCode,
			GradeCode:  in.GradeCode,
			DefectCode: in.DefectCode,
			Operator:   in.Operator,
			TestedAt:   in.TestedAt,
			Remark:     in.Remark,
			CreatedAt:  now,
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}

		res := tx.Model(&model.Bobbin{}).
			Where("lot_id = ? AND status <> ?", lot.ID, "packed").
			Updates(map[string]any{
				"dye_grade":  in.GradeCode,
				"updated_at": now,
			})
		if res.Error != nil {
			return res.Error
		}
		applied = res.RowsAffected

		var ids []int64
		if err := tx.Model(&model.Bobbin{}).
			Where("lot_id = ? AND status <> ?", lot.ID, "packed").
			Pluck("id", &ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			if err := computeFinalGradeWith(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return &record, applied, nil
}

// ListDyeTests 按批次查染判记录，按判定时间倒序。
func (s *QualityService) ListDyeTests(lotID int64) ([]model.DyeTest, error) {
	var tests []model.DyeTest
	q := s.db.Model(&model.DyeTest{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	err := q.Order("id DESC").Limit(200).Find(&tests).Error
	return tests, err
}

// --- Grades & Defects ---

func (s *QualityService) ListGrades(category string) ([]model.Grade, error) {
	var grades []model.Grade
	q := s.db.Model(&model.Grade{})
	if category != "" {
		q = q.Where("category = ?", category)
	}
	err := q.Order("sort_order").Find(&grades).Error
	return grades, err
}

func (s *QualityService) ListDefects() ([]model.Defect, error) {
	var defects []model.Defect
	err := s.db.Find(&defects).Error
	return defects, err
}

func (s *QualityService) ListWeighingRules(lotID int64) ([]model.WeighingRule, error) {
	var rules []model.WeighingRule
	q := s.db.Model(&model.WeighingRule{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	err := q.Find(&rules).Error
	return rules, err
}

func (s *QualityService) CreateWeighingRule(rule *model.WeighingRule) error {
	return s.db.Create(rule).Error
}

// Grade ranking: AAA > AA > AA1 > AA2 > A1 > A
var gradeRank = map[string]int{
	"AAA": 1, "AA": 2, "AA1": 3, "AA2": 4, "A1": 5, "A": 6,
}

func bestGrade() string { return "AAA" }

func worstGrade(a, b string) string {
	ra, oka := gradeRank[a]
	rb, okb := gradeRank[b]
	if !oka {
		return b
	}
	if !okb {
		return a
	}
	if ra > rb {
		return a
	}
	return b
}

// --- Stats ---

func (s *QualityService) GradeDistribution(lotID int64) ([]map[string]any, error) {
	var results []map[string]any
	q := s.db.Model(&model.Bobbin{}).
		Select("final_grade, count(*) as count").
		Where("final_grade IS NOT NULL AND final_grade != ''")
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	err := q.Group("final_grade").Find(&results).Error
	if err != nil {
		return nil, fmt.Errorf("grade distribution: %w", err)
	}
	return results, nil
}
