package service

import (
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
)

func dyeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:dye_%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	// 单连接：:memory: 库按连接隔离，事务换连接会看不到已建的表。
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&model.Lot{}, &model.Bobbin{}, &model.Grade{}, &model.DyeTest{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})
	for _, g := range []model.Grade{
		{Category: "sorting", Code: "AAA", Name: "特等品"},
		{Category: "sorting", Code: "AA", Name: "优等品"},
		{Category: "sorting", Code: "A", Name: "次品"},
	} {
		if err := db.Create(&g).Error; err != nil {
			t.Fatalf("seed grade: %v", err)
		}
	}
	return db
}

// 染判结果必须落到批次内所有未打包丝锭上，并参与最终等级（取最差）。
func TestCreateDyeTest_AppliesGradeToLotBobbins(t *testing.T) {
	db := dyeTestDB(t)
	lot := model.Lot{Code: "G-TEST-1", Status: "active"}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	bobbins := []model.Bobbin{
		{Code: "B-1", LotID: lot.ID, Status: "in_process", SortingGrade: "AAA", FinalGrade: "AAA"},
		{Code: "B-2", LotID: lot.ID, Status: "completed", FinalGrade: "AA"},
		{Code: "B-PACKED", LotID: lot.ID, Status: "packed", FinalGrade: "AAA"},
	}
	if err := db.Create(&bobbins).Error; err != nil {
		t.Fatalf("seed bobbins: %v", err)
	}

	svc := NewQualityService(db)
	rec, applied, err := svc.CreateDyeTest(DyeTestInput{
		LotID: lot.ID, SampleCode: "B-1", GradeCode: "A", DefectCode: "DYE-COLOR",
		Operator: "tester", Remark: "色差",
	})
	if err != nil {
		t.Fatalf("create dye test: %v", err)
	}
	if rec.ID == 0 || rec.LotCode != "G-TEST-1" {
		t.Fatalf("record not filled: %+v", rec)
	}
	if applied != 2 {
		t.Fatalf("applied = %d, want 2 (packed bobbin excluded)", applied)
	}

	var b1, b2, packed model.Bobbin
	db.First(&b1, bobbins[0].ID)
	db.First(&b2, bobbins[1].ID)
	db.First(&packed, bobbins[2].ID)
	if b1.DyeGrade != "A" || b2.DyeGrade != "A" {
		t.Fatalf("dye grade not applied: b1=%q b2=%q", b1.DyeGrade, b2.DyeGrade)
	}
	if packed.DyeGrade != "" || packed.FinalGrade != "AAA" {
		t.Fatalf("packed bobbin must not change: dye=%q final=%q", packed.DyeGrade, packed.FinalGrade)
	}
	if b1.FinalGrade != "A" {
		t.Fatalf("final grade should degrade to A, got %q", b1.FinalGrade)
	}
}

// 等级表里没有的代码必须拒绝：染判等级是降等的依据，不能写进未定义的值。
func TestCreateDyeTest_RejectsUnknownGrade(t *testing.T) {
	db := dyeTestDB(t)
	lot := model.Lot{Code: "G-TEST-2", Status: "active"}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	svc := NewQualityService(db)
	if _, _, err := svc.CreateDyeTest(DyeTestInput{LotID: lot.ID, GradeCode: "ZZZ"}); err == nil {
		t.Fatal("unknown grade should be rejected")
	}
	var count int64
	db.Model(&model.DyeTest{}).Count(&count)
	if count != 0 {
		t.Fatalf("rejected test should not persist, rows = %d", count)
	}
}

// 染判记录按批次可查，按时间倒序。
func TestListDyeTests_ByLot(t *testing.T) {
	db := dyeTestDB(t)
	lot := model.Lot{Code: "G-TEST-3", Status: "active"}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	svc := NewQualityService(db)
	if _, _, err := svc.CreateDyeTest(DyeTestInput{LotID: lot.ID, GradeCode: "AA"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, _, err := svc.CreateDyeTest(DyeTestInput{LotID: lot.ID, GradeCode: "A"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	tests, err := svc.ListDyeTests(lot.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(tests) != 2 || tests[0].GradeCode != "A" {
		t.Fatalf("unexpected tests: %+v", tests)
	}
}
