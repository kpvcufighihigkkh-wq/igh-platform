package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	edgehandler "github.com/igh-platform/igh-platform/internal/edge/handler"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/edge/plugin/sorting"
	"github.com/igh-platform/igh-platform/internal/edge/plugin/warehouse"
	"github.com/igh-platform/igh-platform/internal/edge/plugin/winding"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestMain(m *testing.M) {
	logger.Init("error")
	os.Exit(m.Run())
}

// openE2EDB 用独立命名的内存库，避免中心与边端共用一个 cache=shared 实例。
func openE2EDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s_%s?mode=memory&cache=shared", name, t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	return db
}

func e2ePost(t *testing.T, r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestEdgeOps_EndToEnd 用 httptest 中心 + 内存 sqlite 边端真实 handler，
// 走完整链路：边端本地写 + outbox 入队 → Flush → 中心幂等落库。
func TestEdgeOps_EndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const edgeID = "edge-e2e"
	const apiKey = "test-key"
	occurred := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)

	// ---------- 中心 ----------
	center := openE2EDB(t, "center")
	if err := center.AutoMigrate(
		&model.Lot{}, &model.Bobbin{}, &model.WeighingRule{},
		&model.ProductionLine{}, &model.Doffing{}, &model.Trolley{},
		&model.Pallet{}, &model.Warehouse{}, &model.WarehouseSlot{}, &model.EdgeOp{},
	); err != nil {
		t.Fatalf("center migrate: %v", err)
	}

	line := model.ProductionLine{Code: "L01", StationType: "winding", Status: "running"}
	center.Create(&line)
	lot := model.Lot{Code: "LOT1", Status: "active"}
	center.Create(&lot)
	center.Create(&model.Bobbin{ID: 100, Code: "B1", LotID: lot.ID, CurrentPosition: "winder", Rev: 0})
	center.Create(&model.WeighingRule{LotID: &lot.ID, GradeCode: "AAA", MinWeight: 3.15, MaxWeight: 3.25})
	center.Create(&model.WeighingRule{LotID: &lot.ID, GradeCode: "AA", MinWeight: 3.10, MaxWeight: 3.30})
	centerDoff := model.Doffing{LineID: line.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: lot.ID, EndTime: &occurred, BobbinCount: 1}
	center.Create(&centerDoff)
	// 装载只搬"仍在卷绕机"的丝饼；用一条属于该落筒的锭验证位置变化。
	if err := center.Create(&model.Bobbin{ID: 101, Code: "B2", DoffingID: centerDoff.ID, LotID: lot.ID,
		CurrentPosition: "winder", PlaceInWinder: 1, Rev: 0}).Error; err != nil {
		t.Fatalf("seed center bobbin B2: %v", err)
	}
	center.Create(&model.Pallet{Code: "P1", Status: "created"})
	wh := model.Warehouse{Code: "WH1", Name: "一号库", Rows: 1, Cols: 1, Layers: 1}
	center.Create(&wh)
	center.Create(&model.WarehouseSlot{WarehouseID: wh.ID, RowNo: 1, ColNo: 1, LayerNo: 1, Status: "empty", Rev: 0})

	cr := gin.New()
	edgeGroup := cr.Group("/api/v1/edge")
	edgeGroup.Use(func(c *gin.Context) {
		if c.GetHeader("X-API-Key") != apiKey {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		c.Next()
	})
	edgeGroup.POST("/ops/batch", handleEdgeOpsBatch(center))
	centerSrv := httptest.NewServer(cr)
	defer centerSrv.Close()

	// ---------- 边端 ----------
	edge := openE2EDB(t, "edge")
	if err := edge.AutoMigrate(
		&model.Lot{}, &model.Bobbin{}, &model.WeighingRule{},
		&model.ProductionLine{}, &model.Doffing{}, &model.Trolley{},
		&model.Pallet{}, &model.Warehouse{}, &model.WarehouseSlot{}, &outbox.Op{},
	); err != nil {
		t.Fatalf("edge migrate: %v", err)
	}

	edgeLine := model.ProductionLine{Code: "L01", StationType: "winding", Status: "running"}
	edge.Create(&edgeLine)
	edgeLot := model.Lot{Code: "LOT1", Status: "active"}
	edge.Create(&edgeLot)
	edge.Create(&model.Bobbin{ID: 1, Code: "B1", LotID: edgeLot.ID, Rev: 0})
	edgeDoff := model.Doffing{LineID: edgeLine.ID, WinderName: "L01/W3/left", DoffNo: 5, LotID: edgeLot.ID, EndTime: &occurred, BobbinCount: 1}
	edge.Create(&edgeDoff)
	edgeWh := model.Warehouse{Code: "WH1", Name: "一号库", Rows: 1, Cols: 1, Layers: 1}
	edge.Create(&edgeWh)
	edge.Create(&model.WarehouseSlot{WarehouseID: edgeWh.ID, RowNo: 1, ColNo: 1, LayerNo: 1, Status: "empty", Rev: 0})

	cfg := &config.EdgeConfig{Edge: config.EdgeSection{
		ID: edgeID, Type: "sorting",
		Line:   config.EdgeLine{Code: "L01"},
		Server: config.EdgeServer{URL: centerSrv.URL, APIKey: apiKey},
	}}
	transport := edgehandler.NewTransport(cfg)
	flusher := outbox.NewFlusher(edge, transport, edgeID)

	sortingP := &sorting.Plugin{}
	sortingP.Configure(cfg)
	sortingR := gin.New()
	sortingP.RegisterRoutes(sortingR.Group("/api/v1"), edge)

	windingP := &winding.Plugin{}
	windingP.Configure(cfg)
	windingR := gin.New()
	windingP.RegisterRoutes(windingR.Group("/api/v1"), edge)

	warehouseP := &warehouse.Plugin{}
	warehouseP.Configure(cfg)
	warehouseR := gin.New()
	warehouseP.RegisterRoutes(warehouseR.Group("/api/v1"), edge)

	flush := func(step string) {
		t.Helper()
		if _, err := flusher.Flush(); err != nil {
			t.Fatalf("%s: flush 失败: %v", step, err)
		}
	}

	// 1) 判级
	w := e2ePost(t, sortingR, "/api/v1/quality/sorting",
		map[string]any{"bobbin_code": "B1", "grade": "AA", "defect_code": "D1"})
	if w.Code != 200 {
		t.Fatalf("sorting status=%d body=%s", w.Code, w.Body.String())
	}
	// 抓一条 op 的 op_key 供后面重复投递用。
	var sortOp outbox.Op
	if err := edge.Where("event_type = ?", outbox.EventSortingSet).First(&sortOp).Error; err != nil {
		t.Fatalf("sorting op missing: %v", err)
	}
	flush("sorting")

	var cb model.Bobbin
	center.First(&cb, 100)
	var eb model.Bobbin
	edge.First(&eb, 1)
	if cb.SortingGrade != "AA" || cb.Rev != 1 {
		t.Fatalf("center bobbin = %+v", cb)
	}
	if eb.SortingGrade != cb.SortingGrade {
		t.Fatalf("sorting_grade 不一致: center=%q edge=%q", cb.SortingGrade, eb.SortingGrade)
	}
	if cb.FinalGrade != eb.FinalGrade || cb.FinalGrade == "" {
		t.Fatalf("final_grade 不一致: center=%q edge=%q", cb.FinalGrade, eb.FinalGrade)
	}

	// 2) 称重
	w = e2ePost(t, sortingR, "/api/v1/quality/weighing",
		map[string]any{"bobbin_code": "B1", "weight": 3.20})
	if w.Code != 200 {
		t.Fatalf("weighing status=%d body=%s", w.Code, w.Body.String())
	}
	flush("weighing")
	center.First(&cb, 100)
	edge.First(&eb, 1)
	if cb.Weight == nil || *cb.Weight != 3.20 || cb.WeightGrade != "AAA" {
		t.Fatalf("center 称重结果 = weight=%v grade=%s", cb.Weight, cb.WeightGrade)
	}
	if cb.FinalGrade != eb.FinalGrade {
		t.Fatalf("称重后 final_grade 不一致: center=%q edge=%q", cb.FinalGrade, eb.FinalGrade)
	}

	// 3) 装车
	w = e2ePost(t, windingR, "/api/v1/trolleys/load", map[string]any{
		"number": 7, "rfid": "R7", "lot_id": edgeLot.ID,
		"doffing_ids": fmt.Sprintf("%d", edgeDoff.ID), "line_id": edgeLine.ID,
	})
	if w.Code != 200 {
		t.Fatalf("trolley load status=%d body=%s", w.Code, w.Body.String())
	}
	flush("trolley")
	var trolley model.Trolley
	if err := center.Where("number = ?", 7).First(&trolley).Error; err != nil {
		t.Fatalf("center 未生成料车: %v", err)
	}
	var b2 model.Bobbin
	if err := center.First(&b2, 101).Error; err != nil {
		t.Fatalf("load center bobbin B2: %v", err)
	}
	if b2.CurrentPosition != "trolley" {
		t.Fatalf("center 丝饼位置 = %q, want trolley", b2.CurrentPosition)
	}

	// 4) 仓库入库
	w = e2ePost(t, warehouseR, "/api/v1/warehouses/1/inbound", map[string]any{
		"row": 1, "col": 1, "layer": 1, "occupant_type": "pallet", "occupant_code": "P1",
	})
	if w.Code != 200 {
		t.Fatalf("inbound status=%d body=%s", w.Code, w.Body.String())
	}
	flush("inbound")
	var slot model.WarehouseSlot
	center.Where("warehouse_id = ?", wh.ID).First(&slot)
	if slot.Status != "occupied" || slot.OccupantCode != "P1" || slot.OccupantID == nil {
		t.Fatalf("center 入库库位 = %+v", slot)
	}
	var edgeSlot model.WarehouseSlot
	edge.Where("warehouse_id = ?", edgeWh.ID).First(&edgeSlot)
	if edgeSlot.Status != slot.Status || edgeSlot.OccupantCode != slot.OccupantCode {
		t.Fatalf("入库后两端库位不一致: center=%+v edge=%+v", slot, edgeSlot)
	}

	// 5) 仓库出库
	w = e2ePost(t, warehouseR, "/api/v1/warehouses/1/outbound",
		map[string]any{"row": 1, "col": 1, "layer": 1})
	if w.Code != 200 {
		t.Fatalf("outbound status=%d body=%s", w.Code, w.Body.String())
	}
	flush("outbound")
	center.First(&slot, slot.ID)
	if slot.Status != "empty" || slot.OccupantCode != "" {
		t.Fatalf("center 出库后库位 = %+v", slot)
	}

	// 6) 重复投递同一 op：不得产生第二行/二次副作用。
	center.Model(&model.Bobbin{}).Where("id = 100").Update("sorting_grade", "TAMPER")
	dupPayload, _ := json.Marshal(map[string]any{
		"edge_id": edgeID,
		"ops": []map[string]any{{
			"op_key": sortOp.OpKey, "event_type": sortOp.EventType,
			"biz_key": sortOp.BizKey, "biz_rev": sortOp.BizRev,
			"payload": json.RawMessage(sortOp.Payload),
		}},
	})
	dupReq := httptest.NewRequest(http.MethodPost, "/api/v1/edge/ops/batch", bytes.NewReader(dupPayload))
	dupReq.Header.Set("Content-Type", "application/json")
	dupReq.Header.Set("X-API-Key", apiKey)
	dup := httptest.NewRecorder()
	centerSrv.Config.Handler.ServeHTTP(dup, dupReq)
	if dup.Code != http.StatusOK {
		t.Fatalf("重复投递 status=%d body=%s", dup.Code, dup.Body.String())
	}
	var dupBody struct {
		Data struct {
			Results []struct {
				OpKey  string `json:"op_key"`
				Status string `json:"status"`
			} `json:"results"`
		} `json:"data"`
	}
	json.Unmarshal(dup.Body.Bytes(), &dupBody)
	if len(dupBody.Data.Results) != 1 || dupBody.Data.Results[0].OpKey != sortOp.OpKey {
		t.Fatalf("重复投递响应 = %s", dup.Body.String())
	}
	center.First(&cb, 100)
	if cb.SortingGrade != "TAMPER" {
		t.Fatalf("重复 op 产生了二次副作用: sorting_grade=%q", cb.SortingGrade)
	}
	var opCount int64
	center.Model(&model.EdgeOp{}).Where("op_key = ?", sortOp.OpKey).Count(&opCount)
	if opCount != 1 {
		t.Fatalf("edge_ops 行数 = %d, want 1", opCount)
	}
}
