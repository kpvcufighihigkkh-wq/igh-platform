package packaging

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/shared/model"
)

// TestRevBump_LocalMarks 验证包装工位的本地写入口都会递增丝饼 rev。
//
// 为什么必须递增：边端重启后会全量拉取 bobbins，Inbound 用
// OnConflict UpdateAll 整行覆盖，只在"中心 rev < 本地 rev"时跳过。
// 若上料/出垛只改 current_position 不改 rev，本地 rev 与中心相等，
// 中心那份旧值会把现场刚打的 packing/pallet 标记抹掉，
// 追溯链在包装这一环断掉，而日志里只有一次普通的 pulled reference data。
// 语义与判级/称重一致（每次事实列被本地事务写入都 +1）。
func TestRevBump_LocalMarks(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("intake marks packing and bumps rev", func(t *testing.T) {
		db := newPackagingTestDB(t)
		lot := model.Lot{Code: "LOT-REV-INTAKE", Status: "active"}
		db.Create(&lot)
		b := model.Bobbin{LotID: lot.ID, PlaceInWinder: 1, Status: "completed",
			CurrentPosition: "warehouse", Rev: 0}
		db.Create(&b)

		h := &handler{db: db}
		r := gin.New()
		r.POST("/bobbins/intake", h.intakeBobbins)

		w := postIntake(t, r, map[string]any{"bobbin_ids": []int64{b.ID}})
		if w.Code != http.StatusOK {
			t.Fatalf("intake status = %d, body = %s", w.Code, w.Body.String())
		}

		var after model.Bobbin
		db.First(&after, b.ID)
		if after.CurrentPosition != "packing" {
			t.Fatalf("position = %q, want packing", after.CurrentPosition)
		}
		if after.Rev != 1 {
			t.Fatalf("rev = %d, want 1（不递增则下行旧值会覆盖 packing 标记）", after.Rev)
		}
	})

	t.Run("intake replace reset bumps rev", func(t *testing.T) {
		db := newPackagingTestDB(t)
		old := model.Bobbin{LotID: 1, PlaceInWinder: 1, Status: "completed",
			CurrentPosition: "packing", Rev: 2}
		db.Create(&old)
		fresh := model.Bobbin{LotID: 1, PlaceInWinder: 2, Status: "completed",
			CurrentPosition: "warehouse", Rev: 0}
		db.Create(&fresh)

		h := &handler{db: db}
		r := gin.New()
		r.POST("/bobbins/intake", h.intakeBobbins)
		w := postIntake(t, r, map[string]any{
			"bobbin_ids": []int64{fresh.ID}, "replace": true,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("intake status = %d, body = %s", w.Code, w.Body.String())
		}

		var after model.Bobbin
		db.First(&after, old.ID)
		// 被换盘清场也是本地事实变更，同样要递增 rev；
		// 否则中心旧值会把"已清场"打回 packing。
		if after.CurrentPosition == "packing" || after.Rev != 3 {
			t.Fatalf("清场后 = %+v, want 非 packing 且 rev 3", after)
		}
	})

	t.Run("palletizer marks pallet and bumps rev", func(t *testing.T) {
		db := newPackagingTestDB(t)
		plc := &fakePLC{dev: palletizerDevice()}
		c := newController(t, db, plc)

		lot := model.Lot{Code: "HX-REV-001", Status: "active"}
		db.Create(&lot)
		b := model.Bobbin{Code: "B-REV-001", LotID: lot.ID, PlaceInWinder: 1, Status: "completed",
			CurrentPosition: "packing", Rev: 3}
		db.Create(&b)

		c.HandlePoints("palletizer-13", map[string]any{
			"event_type": "plc_points",
			"values": points(plc.dev, map[string]any{
				fieldPalletComplete: 1,
				fieldLotCode:        "HX-REV-001",
				fieldBobbinCount:    1,
			}),
		})

		var after model.Bobbin
		db.First(&after, b.ID)
		if after.CurrentPosition != "pallet" || after.Status != "packed" {
			t.Fatalf("出垛后 = %+v, want pallet/packed", after)
		}
		if after.Rev != 4 {
			t.Fatalf("rev = %d, want 4（不递增则下行旧值会覆盖出垛标记）", after.Rev)
		}
	})
}
