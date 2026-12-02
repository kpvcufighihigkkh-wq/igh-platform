package service

import (
	"strings"
	"testing"

	"github.com/igh-platform/igh-platform/internal/server/model"
)

// 中心建单必须补上业务编码：没有编码的单无法与边端对齐，
// 也无法被 complete 操作找到。
func TestCreatePackingOrder_GeneratesCode(t *testing.T) {
	db := newPackingTestDB(t)
	svc := NewOrderService(db)

	var codes []string
	for i := 0; i < 2; i++ {
		order := model.PackingOrder{LotID: 1, GradeCode: "AA", TargetQuantity: 48, Status: "pending"}
		if err := svc.CreatePackingOrder(&order); err != nil {
			t.Fatalf("CreatePackingOrder: %v", err)
		}
		if order.Code == nil || !strings.HasPrefix(*order.Code, "PK-center-") {
			t.Fatalf("第 %d 次 code = %v", i+1, order.Code)
		}
		codes = append(codes, *order.Code)
	}
	if codes[0] == codes[1] {
		t.Fatalf("连续建单生成了相同编码 %q", codes[0])
	}
}

func TestCreatePackingOrder_KeepsGivenCode(t *testing.T) {
	db := newPackingTestDB(t)
	svc := NewOrderService(db)

	code := "PK-center-261130-0100"
	order := model.PackingOrder{Code: &code, LotID: 1, GradeCode: "A", TargetQuantity: 10, Status: "pending"}
	if err := svc.CreatePackingOrder(&order); err != nil {
		t.Fatalf("CreatePackingOrder: %v", err)
	}
	var got model.PackingOrder
	db.Where("code = ?", code).First(&got)
	if got.Code == nil || *got.Code != code {
		t.Fatalf("code = %v", got.Code)
	}

	dup := model.PackingOrder{Code: &code, LotID: 1, GradeCode: "A", TargetQuantity: 10}
	if err := svc.CreatePackingOrder(&dup); err != ErrPackingCodeExists {
		t.Fatalf("重复编码应返回 ErrPackingCodeExists, got %v", err)
	}
}

// 存量行没有编码：唯一索引必须允许多行 NULL，否则迁移后第二张旧单就插不进去。
// SQLite 侧在此验证；PostgreSQL 的同类断言见 edge_ops_pg_test.go。
func TestPackingOrderCode_MultipleNullsAllowed(t *testing.T) {
	db := newPackingTestDB(t)

	for i := 0; i < 3; i++ {
		legacy := model.PackingOrder{LotID: 1, GradeCode: "A", TargetQuantity: 10, Status: "completed"}
		if err := db.Create(&legacy).Error; err != nil {
			t.Fatalf("第 %d 张存量单插入失败（唯一索引不应约束 NULL）: %v", i+1, err)
		}
	}

	code := "PK-center-261130-0200"
	if err := db.Create(&model.PackingOrder{Code: &code, LotID: 1, TargetQuantity: 10}).Error; err != nil {
		t.Fatalf("首张带编码订单插入失败: %v", err)
	}
	dup := code
	if err := db.Create(&model.PackingOrder{Code: &dup, LotID: 1, TargetQuantity: 10}).Error; err == nil {
		t.Fatal("相同编码的第二行应被唯一索引拒绝")
	}
}

// 生产库已有 packing_orders 行且没有 code 列：AutoMigrate 必须能就地
// 加列并建唯一索引，且存量行全部为 NULL、互不冲突。
func TestPackingOrderCode_MigrateLegacyTable(t *testing.T) {
	db := newPackingTestDB(t)
	if err := db.Exec(`DROP TABLE packing_orders`).Error; err != nil {
		t.Fatalf("drop legacy table: %v", err)
	}
	if err := db.Exec(`CREATE TABLE packing_orders (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		lot_id INTEGER, grade_code VARCHAR(8), target_quantity INTEGER,
		packed_quantity INTEGER DEFAULT 0, status VARCHAR(16), created_at DATETIME)`).Error; err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := db.Exec(`INSERT INTO packing_orders (lot_id, grade_code, target_quantity, status)
			VALUES (1, 'A', 10, 'completed')`).Error; err != nil {
			t.Fatalf("seed legacy row: %v", err)
		}
	}

	if err := db.AutoMigrate(&model.PackingOrder{}); err != nil {
		t.Fatalf("迁移存量表失败（唯一索引不应约束 NULL）: %v", err)
	}
	var nulls int64
	db.Model(&model.PackingOrder{}).Where("code IS NULL").Count(&nulls)
	if nulls != 3 {
		t.Fatalf("迁移后存量 NULL 行 = %d, want 3", nulls)
	}
	if err := db.Create(&model.PackingOrder{LotID: 1, TargetQuantity: 10}).Error; err != nil {
		t.Fatalf("迁移后新增 NULL 行失败: %v", err)
	}
}
