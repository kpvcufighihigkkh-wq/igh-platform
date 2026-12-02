package service

import (
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/igh-platform/igh-platform/internal/server/model"
)

func newPackingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })

	if err := db.AutoMigrate(
		&model.Pallet{}, &model.PalletBobbin{},
		&model.PackingOrder{}, &model.Bobbin{}, &model.PickingOrder{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// TestProcessPackingComplete_Idempotent 验证同一栈板编码重复上报只落一条。
//
// 边端是"至少一次"投递：网络超时后重传是常态。
// 旧实现直接 Create，重传会撞 code 唯一索引，整条事务回滚，
// 事件被当成失败无限重试——一垛卡死后续所有垛。
func TestProcessPackingComplete_Idempotent(t *testing.T) {
	db := newPackingTestDB(t)
	svc := NewOrderService(db)

	req := PackingCompleteRequest{
		PalletCode:  "12250416130001",
		LotID:       1,
		GradeCode:   "AA",
		BobbinCount: 24,
		Layers:      6,
	}

	first, err := svc.ProcessPackingComplete(req)
	if err != nil {
		t.Fatalf("首次: %v", err)
	}
	second, err := svc.ProcessPackingComplete(req)
	if err != nil {
		t.Fatalf("重传: %v", err)
	}

	if first.ID != second.ID {
		t.Errorf("重传产生了新栈板：first=%d second=%d", first.ID, second.ID)
	}
	var count int64
	db.Model(&model.Pallet{}).Count(&count)
	if count != 1 {
		t.Errorf("栈板数 = %d, want 1", count)
	}
}

// TestProcessPackingComplete_ProgressNotDoubleCounted 验证包装单进度只累加一次。
//
// 旧实现在同一次调用里既 UPDATE packed_quantity + n，
// 又用回读前（其实已是累加后）的 order.PackedQuantity + n 判完成，
// 等价于加了两次，包装单会提前完成。
//
// 目标 100 锭，两垛各 30：累加后是 60，不该完成。
func TestProcessPackingComplete_ProgressNotDoubleCounted(t *testing.T) {
	db := newPackingTestDB(t)

	order := model.PackingOrder{
		PalletizerID: 13, LotID: 1, GradeCode: "AA",
		TargetQuantity: 100, Status: "in_progress",
	}
	if err := db.Create(&order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}

	svc := NewOrderService(db)
	for _, code := range []string{"P-1", "P-2"} {
		req := PackingCompleteRequest{
			PalletCode: code, LotID: 1, GradeCode: "AA",
			BobbinCount: 30, Layers: 6, PackingOrderID: &order.ID,
		}
		if _, err := svc.ProcessPackingComplete(req); err != nil {
			t.Fatalf("%s: %v", code, err)
		}
	}

	var got model.PackingOrder
	db.First(&got, order.ID)
	if got.PackedQuantity != 60 {
		t.Errorf("packed_quantity = %d, want 60（每垛只该加一次 30）", got.PackedQuantity)
	}
	if got.Status == "completed" {
		t.Errorf("60/100 就完成了，进度被重复计数")
	}
}

// TestProcessPackingComplete_CompletesAtTarget 验证达到目标时正常收尾。
func TestProcessPackingComplete_CompletesAtTarget(t *testing.T) {
	db := newPackingTestDB(t)

	order := model.PackingOrder{
		PalletizerID: 13, LotID: 1, GradeCode: "AA",
		TargetQuantity: 48, Status: "in_progress",
	}
	db.Create(&order)

	svc := NewOrderService(db)
	if _, err := svc.ProcessPackingComplete(PackingCompleteRequest{
		PalletCode: "P-1", LotID: 1, GradeCode: "AA",
		BobbinCount: 48, Layers: 6, PackingOrderID: &order.ID,
	}); err != nil {
		t.Fatalf(": %v", err)
	}

	var got model.PackingOrder
	db.First(&got, order.ID)
	if got.Status != "completed" {
		t.Errorf("status = %q, want completed", got.Status)
	}
	if got.CompletedAt == nil {
		t.Error("completed_at 未写入")
	}
}

// TestProcessPackingComplete_LinksBobbins 验证栈板-丝饼关联与丝饼状态。
//
// 没有关联表就只能知道"这垛 24 锭"，不知道是"哪 24 锭"，
// 客诉追溯与 ERP 报工都会断链。
func TestProcessPackingComplete_LinksBobbins(t *testing.T) {
	db := newPackingTestDB(t)

	bobbins := make([]model.Bobbin, 3)
	for i := range bobbins {
		bobbins[i] = model.Bobbin{
			LotID: 1, PlaceInWinder: i + 1,
			Status: "completed", CurrentPosition: "warehouse",
		}
		if err := db.Create(&bobbins[i]).Error; err != nil {
			t.Fatalf("seed bobbin: %v", err)
		}
	}
	ids := []int64{bobbins[0].ID, bobbins[1].ID, bobbins[2].ID}

	svc := NewOrderService(db)
	pallet, err := svc.ProcessPackingComplete(PackingCompleteRequest{
		PalletCode: "P-LINK", LotID: 1, GradeCode: "AA",
		BobbinCount: 3, Layers: 1, BobbinIDs: ids,
	})
	if err != nil {
		t.Fatalf(": %v", err)
	}

	var links []model.PalletBobbin
	db.Where("pallet_id = ?", pallet.ID).Find(&links)
	if len(links) != 3 {
		t.Errorf("关联数 = %d, want 3", len(links))
	}

	var updated []model.Bobbin
	db.Where("id IN ?", ids).Find(&updated)
	for _, b := range updated {
		if b.Status != "packed" {
			t.Errorf("丝饼 %d status = %q, want packed", b.ID, b.Status)
		}
		if b.CurrentPosition != "pallet" {
			t.Errorf("丝饼 %d position = %q, want pallet", b.ID, b.CurrentPosition)
		}
	}
}

// TestProcessPackingComplete_RejectsEmptyCode 验证空编码被拒。
//
// 空编码会撞上"栈板编码为空"的校验，而不是静默写一条 code="" 的记录。
func TestProcessPackingComplete_RejectsEmptyCode(t *testing.T) {
	db := newPackingTestDB(t)
	svc := NewOrderService(db)

	if _, err := svc.ProcessPackingComplete(PackingCompleteRequest{BobbinCount: 1}); err == nil {
		t.Fatal("期望报错，实际成功")
	}
	var count int64
	db.Model(&model.Pallet{}).Count(&count)
	if count != 0 {
		t.Errorf("栈板数 = %d, want 0", count)
	}
}

// TestProcessPackingComplete_ZeroWeightStaysNull 验证重量为 0 存 NULL。
//
// 存 0.000 会被当成真实重量参与平均与报表统计。
func TestProcessPackingComplete_ZeroWeightStaysNull(t *testing.T) {
	db := newPackingTestDB(t)
	svc := NewOrderService(db)

	pallet, err := svc.ProcessPackingComplete(PackingCompleteRequest{
		PalletCode: "P-NOWEIGHT", LotID: 1, GradeCode: "AA", BobbinCount: 1,
	})
	if err != nil {
		t.Fatalf(": %v", err)
	}
	if pallet.TotalWeight != nil {
		t.Errorf("TotalWeight = %v, want nil", *pallet.TotalWeight)
	}
}

// --- V5-G1：订单状态流转必须报告冲突 ---

// seedPickingOrder 造一条指定状态的拣配单。
func seedPickingOrder(t *testing.T, db *gorm.DB, status string) model.PickingOrder {
	t.Helper()
	o := model.PickingOrder{LotID: 1, WarehouseID: 1, GradeCode: "AA", Quantity: 24, Status: status}
	if err := db.Create(&o).Error; err != nil {
		t.Fatalf("seed picking order: %v", err)
	}
	return o
}

// TestStartPickingOrder_PendingToInProgress 验证合法转移仍然成功。
func TestStartPickingOrder_PendingToInProgress(t *testing.T) {
	db := newPackingTestDB(t)
	o := seedPickingOrder(t, db, "pending")
	svc := NewOrderService(db)

	if err := svc.StartPickingOrder(o.ID); err != nil {
		t.Fatalf("pending→in_progress 失败: %v", err)
	}
	var got model.PickingOrder
	db.First(&got, o.ID)
	if got.Status != "in_progress" {
		t.Errorf("status = %q, want in_progress", got.Status)
	}
	if got.StartedAt == nil {
		t.Error("started_at 未写入")
	}
}

// TestCompletePickingOrder_InProgressToCompleted 验证完成转移仍然成功。
func TestCompletePickingOrder_InProgressToCompleted(t *testing.T) {
	db := newPackingTestDB(t)
	o := seedPickingOrder(t, db, "in_progress")
	svc := NewOrderService(db)

	if err := svc.CompletePickingOrder(o.ID); err != nil {
		t.Fatalf("in_progress→completed 失败: %v", err)
	}
	var got model.PickingOrder
	db.First(&got, o.ID)
	if got.Status != "completed" {
		t.Errorf("status = %q, want completed", got.Status)
	}
	if got.CompletedAt == nil {
		t.Error("completed_at 未写入")
	}
}

// TestStartPickingOrder_RepeatRejected 验证重复开始被识别为状态冲突。
//
// RowsAffected==0 说明没有行被更新，绝不能当成成功返回 200：
// 操作工重复点击时会误以为状态已经流转。
func TestStartPickingOrder_RepeatRejected(t *testing.T) {
	db := newPackingTestDB(t)
	o := seedPickingOrder(t, db, "pending")
	svc := NewOrderService(db)

	if err := svc.StartPickingOrder(o.ID); err != nil {
		t.Fatalf("首次开始: %v", err)
	}
	if err := svc.StartPickingOrder(o.ID); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("重复开始 error = %v, want ErrOrderStateConflict", err)
	}
}

// TestCompletePickingOrder_RepeatRejected 验证重复完成被识别为状态冲突。
func TestCompletePickingOrder_RepeatRejected(t *testing.T) {
	db := newPackingTestDB(t)
	o := seedPickingOrder(t, db, "in_progress")
	svc := NewOrderService(db)

	if err := svc.CompletePickingOrder(o.ID); err != nil {
		t.Fatalf("首次完成: %v", err)
	}
	if err := svc.CompletePickingOrder(o.ID); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("重复完成 error = %v, want ErrOrderStateConflict", err)
	}
}

// TestStartPickingOrder_UnknownID 验证未知 id 同样返回状态冲突。
func TestStartPickingOrder_UnknownID(t *testing.T) {
	db := newPackingTestDB(t)
	svc := NewOrderService(db)

	if err := svc.StartPickingOrder(404404); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("未知 id error = %v, want ErrOrderStateConflict", err)
	}
	if err := svc.CompletePickingOrder(404404); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("未知 id 完成 error = %v, want ErrOrderStateConflict", err)
	}
}

// TestStartPackingOrder_RepeatRejected 验证包装单重复开始返回冲突，合法转移仍成功。
func TestStartPackingOrder_RepeatRejected(t *testing.T) {
	db := newPackingTestDB(t)
	o := model.PackingOrder{PalletizerID: 13, LotID: 1, GradeCode: "AA", TargetQuantity: 48, Status: "pending"}
	if err := db.Create(&o).Error; err != nil {
		t.Fatalf("seed packing order: %v", err)
	}
	svc := NewOrderService(db)

	if err := svc.StartPackingOrder(o.ID); err != nil {
		t.Fatalf("pending→in_progress 失败: %v", err)
	}
	if err := svc.StartPackingOrder(o.ID); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("重复开始 error = %v, want ErrOrderStateConflict", err)
	}
	if err := svc.StartPackingOrder(404404); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("未知 id error = %v, want ErrOrderStateConflict", err)
	}
}

// TestCompletePackingOrder_Transitions 验证包装单完成：合法流转成功、重复与未知 id 均返回冲突。
//
// 与拣选单共用 ErrOrderStateConflict：RowsAffected==0 不能当成成功，
// 否则现场重复点击会看到"完成成功"而实际没有任何写入。
func TestCompletePackingOrder_Transitions(t *testing.T) {
	db := newPackingTestDB(t)
	o := model.PackingOrder{PalletizerID: 13, LotID: 1, GradeCode: "AA", TargetQuantity: 48, Status: "in_progress"}
	if err := db.Create(&o).Error; err != nil {
		t.Fatalf("seed packing order: %v", err)
	}
	svc := NewOrderService(db)

	if err := svc.CompletePackingOrder(o.ID); err != nil {
		t.Fatalf("in_progress→completed 失败: %v", err)
	}
	var got model.PackingOrder
	db.First(&got, o.ID)
	if got.Status != "completed" || got.CompletedAt == nil {
		t.Fatalf("order = %+v，want completed 且 completed_at 非空", got)
	}
	if err := svc.CompletePackingOrder(o.ID); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("重复完成 error = %v, want ErrOrderStateConflict", err)
	}
	if err := svc.CompletePackingOrder(404404); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("未知 id error = %v, want ErrOrderStateConflict", err)
	}

	// pending 不能直接完成：必须先在制，否则“完成时间”会出现在从未开工的单上。
	pending := model.PackingOrder{PalletizerID: 13, LotID: 1, GradeCode: "AA", TargetQuantity: 48, Status: "pending"}
	if err := db.Create(&pending).Error; err != nil {
		t.Fatalf("seed pending order: %v", err)
	}
	if err := svc.CompletePackingOrder(pending.ID); !errors.Is(err, ErrOrderStateConflict) {
		t.Fatalf("pending→completed error = %v, want ErrOrderStateConflict", err)
	}
}

// --- V5-G2：未知包装单不能吞掉整垛 ---

// TestProcessPackingComplete_UnknownPackingOrderKeepsPallet 验证坏包裹单 id 不阻断落垛。
//
// 包装单只是可选归属；id 不存在时若整体回滚，刚堆出的栈板与丝饼关联会永久丢失，
// 而边端事件已确认无法重放。此时应落垛、把归属置空并记 warning。
func TestProcessPackingComplete_UnknownPackingOrderKeepsPallet(t *testing.T) {
	db := newPackingTestDB(t)

	bobbins := make([]model.Bobbin, 2)
	for i := range bobbins {
		bobbins[i] = model.Bobbin{LotID: 1, PlaceInWinder: i + 1, Status: "completed", CurrentPosition: "warehouse"}
		if err := db.Create(&bobbins[i]).Error; err != nil {
			t.Fatalf("seed bobbin: %v", err)
		}
	}
	ids := []int64{bobbins[0].ID, bobbins[1].ID}
	bogus := int64(999999)

	svc := NewOrderService(db)
	pallet, err := svc.ProcessPackingComplete(PackingCompleteRequest{
		PalletCode: "P-UNKNOWN-ORDER", LotID: 1, GradeCode: "AA",
		BobbinCount: 2, Layers: 1, BobbinIDs: ids, PackingOrderID: &bogus,
	})
	if err != nil {
		t.Fatalf("未知包装单仍应落垛: %v", err)
	}

	var got model.Pallet
	if err := db.First(&got, pallet.ID).Error; err != nil {
		t.Fatalf("栈板未落库: %v", err)
	}
	if got.PackingOrderID != nil {
		t.Errorf("packing_order_id = %v, want nil（坏 id 应置空）", *got.PackingOrderID)
	}

	var links int64
	db.Model(&model.PalletBobbin{}).Where("pallet_id = ?", pallet.ID).Count(&links)
	if links != 2 {
		t.Errorf("pallet_bobbins = %d, want 2", links)
	}

	var updated []model.Bobbin
	db.Where("id IN ?", ids).Find(&updated)
	for _, b := range updated {
		if b.Status != "packed" || b.CurrentPosition != "pallet" {
			t.Errorf("丝饼 %d = (%q,%q), want (packed,pallet)", b.ID, b.Status, b.CurrentPosition)
		}
	}

	// 不能顺带造出一张幽灵包装单
	var orders int64
	db.Model(&model.PackingOrder{}).Count(&orders)
	if orders != 0 {
		t.Errorf("包装单数 = %d, want 0", orders)
	}
}

// TestProcessPackingComplete_ProgressAddsOnce 验证正常 id 只累加一次，
// 且同一栈板重复提交不会重复累加。
func TestProcessPackingComplete_ProgressAddsOnce(t *testing.T) {
	db := newPackingTestDB(t)

	order := model.PackingOrder{
		PalletizerID: 13, LotID: 1, GradeCode: "AA",
		TargetQuantity: 100, Status: "in_progress",
	}
	if err := db.Create(&order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}

	svc := NewOrderService(db)
	req := PackingCompleteRequest{
		PalletCode: "P-ONCE", LotID: 1, GradeCode: "AA",
		BobbinCount: 24, Layers: 6, PackingOrderID: &order.ID,
	}
	if _, err := svc.ProcessPackingComplete(req); err != nil {
		t.Fatalf("首次: %v", err)
	}
	if _, err := svc.ProcessPackingComplete(req); err != nil {
		t.Fatalf("重复提交: %v", err)
	}

	var got model.PackingOrder
	db.First(&got, order.ID)
	if got.PackedQuantity != 24 {
		t.Errorf("packed_quantity = %d, want 24（重复提交不得重复累加）", got.PackedQuantity)
	}
}

// 先落垛、后建单：当时无归属的垛在后续补录时回填归属，进度只累加一次。
//
// 这条路径用于"PLC 事件先到、包装单后到"以及历史无归属垛的补救：
// 重复上报同一 pallet_code 不得把进度加两遍。
func TestProcessPackingComplete_BackfillsUnownedPallet(t *testing.T) {
	db := newPackingTestDB(t)
	svc := NewOrderService(db)

	code := "PK-center-261130-9001"
	order := model.PackingOrder{Code: &code, LotID: 1, GradeCode: "AA",
		TargetQuantity: 48, Status: "in_progress"}
	if err := db.Create(&order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
	db.Create(&model.Pallet{Code: "PLT-B1", LotID: 1, BobbinCount: 12, Status: "created"})

	req := PackingCompleteRequest{
		PalletCode: "PLT-B1", LotID: 1, GradeCode: "AA", BobbinCount: 12,
		PackingOrderID: &order.ID,
	}
	if _, err := svc.ProcessPackingComplete(req); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	var p model.Pallet
	db.Where("code = ?", "PLT-B1").First(&p)
	if p.PackingOrderID == nil || *p.PackingOrderID != order.ID {
		t.Fatalf("回填后归属 = %v, want %d", p.PackingOrderID, order.ID)
	}
	var reloaded model.PackingOrder
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("packed_quantity = %d, want 12", reloaded.PackedQuantity)
	}

	// 再次补录：已归属，不得重复累加。
	if _, err := svc.ProcessPackingComplete(req); err != nil {
		t.Fatalf("replay: %v", err)
	}
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("重放后 packed_quantity = %d, want 12", reloaded.PackedQuantity)
	}
}
