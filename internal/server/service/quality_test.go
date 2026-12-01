package service

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
)

func testQualityDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Bobbin{}, &model.WeighingRule{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		sqlDB.Close()
	})
	return db
}

// 称重规则是「区间对应等级」：重量落在哪个区间就取哪个等级，
// 区间越窄等级越高；落在所有区间之外判次品 A。
//
// 旧实现方向相反：重量越出某条规则就取该规则等级，种子数据里
// 3.35kg 会被第一条 AAA 规则（3.15-3.25）判成 AAA。
func TestEvaluateWeightGrade_BandsMapToGrades(t *testing.T) {
	db := testQualityDB(t)
	svc := NewQualityService(db)

	lotID := int64(1)
	for _, r := range []model.WeighingRule{
		{LotID: &lotID, GradeCode: "AAA", MinWeight: 3.15, MaxWeight: 3.25},
		{LotID: &lotID, GradeCode: "AA", MinWeight: 3.10, MaxWeight: 3.30},
		{LotID: &lotID, GradeCode: "A1", MinWeight: 3.00, MaxWeight: 3.40},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		weight float64
		want   string
	}{
		{3.20, "AAA"}, // 最窄区间
		{3.15, "AAA"}, // 边界包含
		{3.25, "AAA"},
		{3.27, "AA"},
		{3.35, "A1"},
		{3.50, "A"}, // 全部区间之外
		{2.90, "A"},
	}
	for _, c := range cases {
		if got := svc.evaluateWeightGrade(lotID, c.weight); got != c.want {
			t.Errorf("weight %.2f: got %q, want %q", c.weight, got, c.want)
		}
	}
}

// 批次规则优先于全局规则：有批次规则时不再看全局窗口，
// 否则全局的宽窗口会把批次专属的窄窗口架空。
func TestEvaluateWeightGrade_LotRulesOverrideGlobal(t *testing.T) {
	db := testQualityDB(t)
	svc := NewQualityService(db)

	if err := db.Create(&model.WeighingRule{
		GradeCode: "AAA", MinWeight: 3.00, MaxWeight: 4.00, // 全局宽窗口
	}).Error; err != nil {
		t.Fatal(err)
	}
	lotID := int64(2)
	if err := db.Create(&model.WeighingRule{
		LotID: &lotID, GradeCode: "AA", MinWeight: 3.10, MaxWeight: 3.30, // 批次窄窗口
	}).Error; err != nil {
		t.Fatal(err)
	}

	if got := svc.evaluateWeightGrade(lotID, 3.20); got != "AA" {
		t.Errorf("有批次规则时应取批次等级 AA，got %q", got)
	}
	// 没有批次规则的批次仍用全局规则
	if got := svc.evaluateWeightGrade(99, 3.20); got != "AAA" {
		t.Errorf("无批次规则时应回退全局规则 AAA，got %q", got)
	}
}

// 完全没有规则时不判等：没有标准就没有次品，保持 pass。
func TestEvaluateWeightGrade_NoRulesIsPass(t *testing.T) {
	db := testQualityDB(t)
	svc := NewQualityService(db)

	if got := svc.evaluateWeightGrade(1, 3.2); got != "pass" {
		t.Errorf("无规则时 got %q, want pass", got)
	}
}
