package winding

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
)

// 同车号二次装车在边端也要并入同一辆车：
// 现场看到的是本地行，若建两行 7 号车，"当前装载"就得靠人工拼接。
func TestLoadTrolley_SameNumberAccumulates(t *testing.T) {
	db := testDB(t)
	if err := db.AutoMigrate(&model.Trolley{}, &outbox.Op{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var line model.ProductionLine
	if err := db.Where("code = ?", "L01").First(&line).Error; err != nil {
		t.Fatalf("seed line: %v", err)
	}
	var lot model.Lot
	if err := db.Where("code = ?", "G2091200482S").First(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}

	e1 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	e2 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	d1 := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &e1}
	d2 := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 6, LotID: lot.ID, EndTime: &e2}
	if err := db.Create(&d1).Error; err != nil {
		t.Fatalf("seed doffing1: %v", err)
	}
	if err := db.Create(&d2).Error; err != nil {
		t.Fatalf("seed doffing2: %v", err)
	}

	r := newTrolleyLoadRouter(db, "edge-winding-test")
	load := func(doffID int64) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"number": 7, "rfid": "R7", "lot_id": lot.ID, "line_id": line.ID,
			"doffing_ids": fmt.Sprintf("%d", doffID),
		})
		req := httptest.NewRequest(http.MethodPost, "/trolleys/load", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	if w := load(d1.ID); w.Code != http.StatusOK {
		t.Fatalf("首趟装车 status = %d, body = %s", w.Code, w.Body.String())
	}
	if w := load(d2.ID); w.Code != http.StatusOK {
		t.Fatalf("第二趟装车 status = %d, body = %s", w.Code, w.Body.String())
	}

	var trolleys []model.Trolley
	db.Where("number = ?", 7).Find(&trolleys)
	if len(trolleys) != 1 {
		t.Fatalf("同车号应有且仅有一辆车，实际 %d 辆", len(trolleys))
	}
	ids, err := parseLocalDoffingIDs(trolleys[0].DoffingIDs)
	if err != nil {
		t.Fatalf("doffing_ids 解析失败: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("两趟落筒应合并为 2 个，实际 %v", ids)
	}

	var opCount int64
	db.Model(&outbox.Op{}).Where("event_type = ?", outbox.EventTrolleyLoad).Count(&opCount)
	if opCount != 2 {
		t.Fatalf("每趟装车都应上行一条 op，实际 %d 条", opCount)
	}
}

// 车号与 RFID 指向不同的车：本地同样拒绝，交现场核对。
func TestLoadTrolley_IdentityConflictReturns409(t *testing.T) {
	db := testDB(t)
	if err := db.AutoMigrate(&model.Trolley{}, &outbox.Op{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var line model.ProductionLine
	if err := db.Where("code = ?", "L01").First(&line).Error; err != nil {
		t.Fatalf("seed line: %v", err)
	}
	var lot model.Lot
	if err := db.Where("code = ?", "G2091200482S").First(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	end := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	d := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &end}
	if err := db.Create(&d).Error; err != nil {
		t.Fatalf("seed doffing: %v", err)
	}
	if err := db.Create(&model.Trolley{Number: 7, RFID: "R7", Status: "loaded"}).Error; err != nil {
		t.Fatalf("seed trolley: %v", err)
	}

	r := newTrolleyLoadRouter(db, "edge-winding-test")
	body, _ := json.Marshal(map[string]any{
		"number": 8, "rfid": "R7", "lot_id": lot.ID, "line_id": line.ID,
		"doffing_ids": fmt.Sprintf("%d", d.ID),
	})
	req := httptest.NewRequest(http.MethodPost, "/trolleys/load", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("车号与 RFID 冲突 status = %d, want 409, body = %s", w.Code, w.Body.String())
	}
	var cnt int64
	db.Model(&model.Trolley{}).Where("number = ?", 8).Count(&cnt)
	if cnt != 0 {
		t.Fatalf("冲突时不得建车，实际建了 %d 辆", cnt)
	}
}

func newTrolleyLoadRouter(db *gorm.DB, edgeID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	h := &handler{db: db, edgeID: edgeID}
	r := gin.New()
	r.POST("/trolleys/load", h.loadTrolley)
	return r
}
