package eventbus

import (
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	sharedlogger "github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/protocol"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

func newPackingDispatchDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newDispatchTestDB(t)
	if err := db.AutoMigrate(&model.Lot{}, &model.PackingOrder{}, &model.Pallet{},
		&model.PalletBobbin{}, &model.Bobbin{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func packingEvent(palletCode, orderCode string, bobbinCount int) types.EdgeEvent {
	return types.EdgeEvent{
		EventType: protocol.EventPackingComplete,
		Payload: map[string]any{
			"pallet_code":        palletCode,
			"lot_code":           "LOT-DISP",
			"grade":              "AA",
			"bobbin_count":       bobbinCount,
			"layers":             3,
			"packing_order_code": orderCode,
		},
	}
}

// TestDispatcher_PackingCompleteResolvesOrderByCode 验证中心按业务编码解析包装单。
//
// 边端自增 id 与中心不同域，packing_complete 事件只带编码；
// 解析到中心 id 才能把垛挂上单并累加进度。
// 同时验证：
//   - 未知编码仍落垛（实体垛已经堆出来了），只是无归属并告警；
//   - 同 pallet_code 重放不重复累加（至少一次投递的正常重传）。
func TestDispatcher_PackingCompleteResolvesOrderByCode(t *testing.T) {
	db := newPackingDispatchDB(t)
	lot := model.Lot{Code: "LOT-DISP", Status: "active"}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	code := "PK-DISP-0001"
	order := model.PackingOrder{Code: &code, LotID: lot.ID, GradeCode: "AA",
		TargetQuantity: 48, Status: "in_progress"}
	if err := db.Create(&order).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}

	d := NewDispatcher(db, config.Modules{Packaging: true}, nil, nil)

	// 1) 编码命中：垛挂到中心订单上，进度按锭数累加。
	d.Dispatch(packingEvent("PLT-DISP-1", code, 12))
	var pallet model.Pallet
	if err := db.Where("code = ?", "PLT-DISP-1").First(&pallet).Error; err != nil {
		t.Fatalf("垛未落库: %v", err)
	}
	if pallet.PackingOrderID == nil || *pallet.PackingOrderID != order.ID {
		t.Fatalf("packing_order_id = %v, want %d", pallet.PackingOrderID, order.ID)
	}
	var reloaded model.PackingOrder
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("packed_quantity = %d, want 12", reloaded.PackedQuantity)
	}

	// 2) 未知编码：垛仍落库但无归属，并需要一条告警让现场核对。
	core, logs := observer.New(zapcore.WarnLevel)
	prev := sharedlogger.L
	sharedlogger.L = zap.New(core).Sugar()
	d.Dispatch(packingEvent("PLT-DISP-2", "PK-NOT-IN-CENTER", 5))
	sharedlogger.L = prev
	var orphan model.Pallet
	if err := db.Where("code = ?", "PLT-DISP-2").First(&orphan).Error; err != nil {
		t.Fatalf("无归属垛未落库: %v", err)
	}
	if orphan.PackingOrderID != nil {
		t.Fatalf("未知编码不应挂单，packing_order_id = %v", *orphan.PackingOrderID)
	}
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("未知编码不应改任何订单进度，packed_quantity = %d", reloaded.PackedQuantity)
	}
	found := false
	for _, e := range logs.All() {
		if e.LoggerName == "" && e.Message == "packing complete: 包装单未到中心，按无归属落垛" {
			found = true
			if got, _ := e.ContextMap()["pallet_code"].(string); got != "PLT-DISP-2" {
				t.Errorf("告警 pallet_code = %q, want PLT-DISP-2", got)
			}
		}
	}
	if !found {
		t.Fatalf("未知编码没有告警，日志条目: %v", logs.AllUntimed())
	}

	// 3) 同 pallet_code 重放：不新增行、不重复累加。
	d.Dispatch(packingEvent("PLT-DISP-1", code, 12))
	var count int64
	db.Model(&model.Pallet{}).Where("code = ?", "PLT-DISP-1").Count(&count)
	if count != 1 {
		t.Fatalf("重放后同编码垛行数 = %d, want 1", count)
	}
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("重放后 packed_quantity = %d, want 12（不得二次累加）", reloaded.PackedQuantity)
	}
}

// TestDispatcher_PackingCompleteResolvesBobbinCodes 验证中心按 lot_id + code 解析丝饼 id。
//
// 边端自增 id 与中心不同域，事件里的 bobbin_ids 即便存在也不能直接使用：
// 直接当中心 id 会把垛挂到别的锭上，且事后无法发现。只有 bobbin_codes
// 是可信的跨端业务键。
func TestDispatcher_PackingCompleteResolvesBobbinCodes(t *testing.T) {
	db := newPackingDispatchDB(t)
	lot := model.Lot{Code: "LOT-DISP", Status: "active"}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	b1 := model.Bobbin{ID: 101, Code: "C-1", LotID: lot.ID, CurrentPosition: "packing"}
	b2 := model.Bobbin{ID: 102, Code: "C-2", LotID: lot.ID, CurrentPosition: "packing"}
	// 这个锭不会被本垛选中：用来验证旧字段 bobbin_ids 确实被忽略。
	other := model.Bobbin{ID: 103, Code: "C-OTHER", LotID: lot.ID, CurrentPosition: "packing"}
	for _, b := range []*model.Bobbin{&b1, &b2, &other} {
		if err := db.Create(b).Error; err != nil {
			t.Fatalf("seed bobbin: %v", err)
		}
	}

	d := NewDispatcher(db, config.Modules{Packaging: true}, nil, nil)
	d.Dispatch(types.EdgeEvent{
		EventType: protocol.EventPackingComplete,
		Payload: map[string]any{
			"pallet_code":  "PLT-CODE-1",
			"lot_code":     "LOT-DISP",
			"grade":        "AA",
			"bobbin_count": 2,
			"layers":       1,
			"bobbin_codes": []any{"C-1", "C-2"},
			// 旧事件字段：103 是边端自增 id，恰好与中心无关的锭同号，
			// 若被采用就会把别的锭挂到这垛上。
			"bobbin_ids": []any{103, 999},
		},
	})

	var pallet model.Pallet
	if err := db.Where("code = ?", "PLT-CODE-1").First(&pallet).Error; err != nil {
		t.Fatalf("垛未落库: %v", err)
	}
	var links []model.PalletBobbin
	if err := db.Where("pallet_id = ?", pallet.ID).Order("bobbin_id").Find(&links).Error; err != nil {
		t.Fatalf("查关联失败: %v", err)
	}
	if len(links) != 2 || links[0].BobbinID != 101 || links[1].BobbinID != 102 {
		t.Fatalf("pallet_bobbins = %+v, want bobbin 101/102（按 code 解析）", links)
	}
	var untouched model.Bobbin
	db.First(&untouched, 103)
	if untouched.CurrentPosition != "packing" {
		t.Fatalf("旧字段 bobbin_ids 被采用了：bobbin 103 position = %q", untouched.CurrentPosition)
	}

	// 只有旧 bobbin_ids、没有 bobbin_codes 的事件：不建立任何关联。
	d.Dispatch(types.EdgeEvent{
		EventType: protocol.EventPackingComplete,
		Payload: map[string]any{
			"pallet_code":  "PLT-CODE-2",
			"lot_code":     "LOT-DISP",
			"grade":        "AA",
			"bobbin_count": 1,
			"layers":       1,
			"bobbin_ids":   []any{101},
		},
	})
	var orphan model.Pallet
	if err := db.Where("code = ?", "PLT-CODE-2").First(&orphan).Error; err != nil {
		t.Fatalf("仅带旧 id 的垛未落库: %v", err)
	}
	var n int64
	db.Model(&model.PalletBobbin{}).Where("pallet_id = ?", orphan.ID).Count(&n)
	if n != 0 {
		t.Fatalf("仅带旧 bobbin_ids 时不应建关联，实际 %d 行", n)
	}
}
