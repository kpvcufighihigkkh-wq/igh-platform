package eventbus

import (
	"testing"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/protocol"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

func doffingEvent() types.EdgeEvent {
	return types.EdgeEvent{
		EventType: protocol.EventDoffing,
		Payload: map[string]any{
			"line_code":    "L01",
			"winder_name":  "L01/W1/left",
			"lot_code":     "LOT-W",
			"doff_no":      1,
			"bobbin_count": 2,
			"end_time":     "2026-12-01T08:00:00+08:00",
		},
	}
}

// winding 模块关闭后落筒事件不得入库：模块开关是现场停用该功能的唯一手段，
// 只隐藏页面而数据继续写入，等于开关没关。
func TestDispatcher_DoffingRespectsWindingSwitch(t *testing.T) {
	db := newDispatchTestDB(t)
	if err := db.AutoMigrate(&model.ProductionLine{}, &model.Lot{},
		&model.Doffing{}, &model.Bobbin{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.Create(&model.ProductionLine{Code: "L01", Status: "running", ProductType: "FDY"}).Error; err != nil {
		t.Fatalf("seed line: %v", err)
	}
	if err := db.Create(&model.Lot{Code: "LOT-W", Status: "active"}).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	off := NewDispatcher(db, config.Modules{Winding: false}, nil, nil)
	off.Dispatch(doffingEvent())

	var n int64
	db.Model(&model.Doffing{}).Count(&n)
	if n != 0 {
		t.Fatalf("winding 关闭时不应入库，实际 %d 条落筒", n)
	}

	// 打开开关后同样的事件可以入库，证明拦截点只在开关。
	on := NewDispatcher(db, config.Modules{Winding: true}, nil, nil)
	on.Dispatch(doffingEvent())
	db.Model(&model.Doffing{}).Count(&n)
	if n != 1 {
		t.Fatalf("winding 开启后应入库，实际 %d 条落筒", n)
	}
}
