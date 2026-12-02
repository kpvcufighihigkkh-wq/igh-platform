package packaging

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func newPackingOrderTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:packing_order_%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })

	if err := db.AutoMigrate(&model.Lot{}, &model.PackingOrder{}, &model.PickingOrder{},
		&model.Warehouse{}, &model.Pallet{}, &model.Bobbin{}, &outbox.Op{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func packingOrderRouter(db *gorm.DB, edgeID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	h := &handler{db: db, edgeID: edgeID}
	r := gin.New()
	r.POST("/packing-orders", h.createPackingOrder)
	r.PUT("/packing-orders/:id/start", h.startPackingOrder)
	r.PUT("/packing-orders/:id/complete", h.completePackingOrder)
	return r
}

func doJSON(t *testing.T, r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

type packingOrderResp struct {
	Code int `json:"code"`
	Data struct {
		ID     int64   `json:"id"`
		Code   *string `json:"code"`
		Status string  `json:"status"`
	} `json:"data"`
}

func decodePackingOrder(t *testing.T, w *httptest.ResponseRecorder) packingOrderResp {
	t.Helper()
	var resp packingOrderResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败：%v，body = %s", err, w.Body.String())
	}
	return resp
}

func countOps(t *testing.T, db *gorm.DB, eventType string) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&outbox.Op{}).Where("event_type = ?", eventType).Count(&n).Error; err != nil {
		t.Fatalf("count ops: %v", err)
	}
	return n
}

// 建单必须与 outbox 入队同事务：现场看到"单已建"而中心永远收不到，
// 或中心收到一张本地不存在的单，都是不可接受的中间态。
func TestCreatePackingOrder_WritesOrderAndOutbox(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-1", Status: "active"}
	db.Create(&lot)
	r := packingOrderRouter(db, "edge-pk-01")

	w := doJSON(t, r, http.MethodPost, "/packing-orders", map[string]any{
		"lot_id": lot.ID, "grade_code": "AA", "target_quantity": 48,
		"palletizer_id": 13, "code": "PK-edge-pk-01-261130-0001",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	resp := decodePackingOrder(t, w)
	if resp.Data.Code == nil || *resp.Data.Code != "PK-edge-pk-01-261130-0001" {
		t.Fatalf("code = %v", resp.Data.Code)
	}
	if resp.Data.Status != "pending" {
		t.Fatalf("status = %q", resp.Data.Status)
	}

	var order model.PackingOrder
	if err := db.Where("code = ?", "PK-edge-pk-01-261130-0001").First(&order).Error; err != nil {
		t.Fatalf("订单未落库: %v", err)
	}
	if order.LotID != lot.ID || order.GradeCode != "AA" || order.TargetQuantity != 48 || order.PalletizerID != 13 {
		t.Fatalf("订单字段 = %+v", order)
	}
	if order.PackedQuantity != 0 {
		t.Fatalf("packed_quantity = %d, want 0", order.PackedQuantity)
	}

	var ops []outbox.Op
	db.Find(&ops)
	if len(ops) != 1 {
		t.Fatalf("outbox 行数 = %d, want 1", len(ops))
	}
	op := ops[0]
	if op.EventType != outbox.EventPackingOrderCreate || op.BizKey != *resp.Data.Code ||
		op.BizRev != 0 || op.Status != outbox.StatusPending {
		t.Fatalf("outbox op = %+v", op)
	}

	var payload struct {
		Code           string `json:"code"`
		LotCode        string `json:"lot_code"`
		GradeCode      string `json:"grade_code"`
		PalletizerID   int64  `json:"palletizer_id"`
		TargetQuantity int    `json:"target_quantity"`
		CreatedAt      string `json:"created_at"`
		Status         string `json:"status"`
	}
	if err := json.Unmarshal([]byte(op.Payload), &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	if payload.Code != *resp.Data.Code || payload.LotCode != "LOT-PK-1" ||
		payload.GradeCode != "AA" || payload.PalletizerID != 13 ||
		payload.TargetQuantity != 48 || payload.Status != "pending" {
		t.Fatalf("payload = %+v", payload)
	}
	if _, err := time.Parse(time.RFC3339, payload.CreatedAt); err != nil {
		t.Fatalf("created_at 不是 RFC3339: %q", payload.CreatedAt)
	}
}

// 未给编码时边端本地生成，且同一天连续建单不能重号。
func TestCreatePackingOrder_GeneratesCode(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-2", Status: "active"}
	db.Create(&lot)
	r := packingOrderRouter(db, "edge-pk-02")

	var codes []string
	for i := 0; i < 2; i++ {
		w := doJSON(t, r, http.MethodPost, "/packing-orders", map[string]any{
			"lot_id": lot.ID, "grade_code": "A", "target_quantity": 24,
		})
		if w.Code != http.StatusCreated {
			t.Fatalf("第 %d 次 status = %d, body = %s", i+1, w.Code, w.Body.String())
		}
		resp := decodePackingOrder(t, w)
		if resp.Data.Code == nil || !strings.HasPrefix(*resp.Data.Code, "PK-edge-pk-02-") {
			t.Fatalf("第 %d 次 code = %v", i+1, resp.Data.Code)
		}
		codes = append(codes, *resp.Data.Code)
	}
	if codes[0] == codes[1] {
		t.Fatalf("连续建单生成了相同编码 %q", codes[0])
	}
}

// 重复编码必须整体回滚：订单与 outbox 都不能留下半条。
func TestCreatePackingOrder_DuplicateCodeRollsBack(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-3", Status: "active"}
	db.Create(&lot)
	r := packingOrderRouter(db, "edge-pk-03")

	body := map[string]any{
		"lot_id": lot.ID, "grade_code": "AA", "target_quantity": 48,
		"code": "PK-edge-pk-03-261130-0001",
	}
	if w := doJSON(t, r, http.MethodPost, "/packing-orders", body); w.Code != http.StatusCreated {
		t.Fatalf("首次建单 status = %d, body = %s", w.Code, w.Body.String())
	}
	w := doJSON(t, r, http.MethodPost, "/packing-orders", body)
	if w.Code != http.StatusConflict {
		t.Fatalf("重复建单 status = %d, want 409, body = %s", w.Code, w.Body.String())
	}

	var orders int64
	db.Model(&model.PackingOrder{}).Count(&orders)
	if orders != 1 {
		t.Fatalf("订单行数 = %d, want 1", orders)
	}
	if n := countOps(t, db, outbox.EventPackingOrderCreate); n != 1 {
		t.Fatalf("create op 行数 = %d, want 1（重复尝试不得留 op）", n)
	}
}

func TestCreatePackingOrder_RejectsUnknownLot(t *testing.T) {
	db := newPackingOrderTestDB(t)
	r := packingOrderRouter(db, "edge-pk-04")

	w := doJSON(t, r, http.MethodPost, "/packing-orders", map[string]any{
		"lot_id": 9999, "grade_code": "A", "target_quantity": 10,
	})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body = %s", w.Code, w.Body.String())
	}
	var orders int64
	db.Model(&model.PackingOrder{}).Count(&orders)
	if orders != 0 {
		t.Fatalf("订单行数 = %d, want 0", orders)
	}
	if n := countOps(t, db, outbox.EventPackingOrderCreate); n != 0 {
		t.Fatalf("create op 行数 = %d, want 0", n)
	}
}

func TestCreatePackingOrder_RejectsZeroTarget(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-5", Status: "active"}
	db.Create(&lot)
	r := packingOrderRouter(db, "edge-pk-05")

	w := doJSON(t, r, http.MethodPost, "/packing-orders", map[string]any{
		"lot_id": lot.ID, "grade_code": "A", "target_quantity": 0,
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", w.Code, w.Body.String())
	}
	var orders int64
	db.Model(&model.PackingOrder{}).Count(&orders)
	if orders != 0 {
		t.Fatalf("订单行数 = %d, want 0", orders)
	}
}

// 完成动作：本地置 completed + completed_at，同事务入队 complete；
// 重复点击返回 409 且不新增 op。
func TestCompletePackingOrder_MarksCompletedAndEnqueues(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-6", Status: "active"}
	db.Create(&lot)
	r := packingOrderRouter(db, "edge-pk-06")

	w := doJSON(t, r, http.MethodPost, "/packing-orders", map[string]any{
		"lot_id": lot.ID, "grade_code": "AA", "target_quantity": 48,
		"code": "PK-edge-pk-06-261130-0001",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("建单 status = %d, body = %s", w.Code, w.Body.String())
	}
	created := decodePackingOrder(t, w)

	w = doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/complete", created.Data.ID), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("完成 status = %d, body = %s", w.Code, w.Body.String())
	}

	var order model.PackingOrder
	db.First(&order, created.Data.ID)
	if order.Status != "completed" || order.CompletedAt == nil {
		t.Fatalf("order = %+v", order)
	}

	var completeOp outbox.Op
	if err := db.Where("event_type = ?", outbox.EventPackingOrderComplete).First(&completeOp).Error; err != nil {
		t.Fatalf("complete op 未入队: %v", err)
	}
	if completeOp.BizKey != "PK-edge-pk-06-261130-0001" || completeOp.BizRev != 1 {
		t.Fatalf("complete op = %+v", completeOp)
	}
	var payload struct {
		Code        string `json:"code"`
		CompletedAt string `json:"completed_at"`
		Status      string `json:"status"`
	}
	json.Unmarshal([]byte(completeOp.Payload), &payload)
	if payload.Code != completeOp.BizKey || payload.Status != "completed" {
		t.Fatalf("complete payload = %+v", payload)
	}
	if _, err := time.Parse(time.RFC3339, payload.CompletedAt); err != nil {
		t.Fatalf("completed_at 不是 RFC3339: %q", payload.CompletedAt)
	}

	// 重复点击：409，且不新增 op。
	w = doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/complete", created.Data.ID), nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("重复完成 status = %d, want 409, body = %s", w.Code, w.Body.String())
	}
	if n := countOps(t, db, outbox.EventPackingOrderComplete); n != 1 {
		t.Fatalf("complete op 行数 = %d, want 1", n)
	}
}

// 存量单没有业务编码：完成动作无法生成上行键，必须明确拒绝，
// 而不是发一条中心无法识别的空 code 操作。
func TestCompletePackingOrder_RejectsMissingCode(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-7", Status: "active"}
	db.Create(&lot)
	legacy := model.PackingOrder{LotID: lot.ID, GradeCode: "A", TargetQuantity: 10, Status: "in_progress"}
	db.Create(&legacy)
	r := packingOrderRouter(db, "edge-pk-07")

	w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/complete", legacy.ID), nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body = %s", w.Code, w.Body.String())
	}
	var order model.PackingOrder
	db.First(&order, legacy.ID)
	if order.Status != "in_progress" {
		t.Fatalf("存量单状态被改动: %q", order.Status)
	}
	if n := countOps(t, db, outbox.EventPackingOrderComplete); n != 0 {
		t.Fatalf("complete op 行数 = %d, want 0", n)
	}
}

// 开始包装单：本地 pending→in_progress 与 start 上行必须同事务。
//
// 中心靠 start 事实才知道现场已经开工；只改本地不发，中心会一直停在 pending，
// 大屏上的"在制"与实际不符。重复开始返回 409，且不得再堆一条 op。
func TestStartPackingOrder_MarksInProgressAndEnqueues(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-S1", Status: "active"}
	db.Create(&lot)
	r := packingOrderRouter(db, "edge-pk-s1")

	w := doJSON(t, r, http.MethodPost, "/packing-orders", map[string]any{
		"lot_id": lot.ID, "grade_code": "AA", "target_quantity": 48,
		"code": "PK-edge-pk-s1-261130-0001",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("建单 status = %d, body = %s", w.Code, w.Body.String())
	}
	created := decodePackingOrder(t, w)

	w = doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/start", created.Data.ID), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("开始 status = %d, body = %s", w.Code, w.Body.String())
	}

	var order model.PackingOrder
	db.First(&order, created.Data.ID)
	if order.Status != "in_progress" || order.StartedAt == nil {
		t.Fatalf("order = %+v，want in_progress 且 started_at 非空", order)
	}

	var startOp outbox.Op
	if err := db.Where("event_type = ?", outbox.EventPackingOrderStart).First(&startOp).Error; err != nil {
		t.Fatalf("start op 未入队: %v", err)
	}
	if startOp.BizKey != "PK-edge-pk-s1-261130-0001" || startOp.BizRev != 2 {
		t.Fatalf("start op = %+v，want biz_key=编码 rev=2", startOp)
	}
	// create=0、start=2 必须落到不同 op_key，不能互相覆盖。
	var createOp outbox.Op
	db.Where("event_type = ?", outbox.EventPackingOrderCreate).First(&createOp)
	if createOp.OpKey == startOp.OpKey {
		t.Fatalf("create 与 start 的 op_key 相同: %q", startOp.OpKey)
	}

	var payload struct {
		Code      string `json:"code"`
		StartedAt string `json:"started_at"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal([]byte(startOp.Payload), &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	if payload.Code != startOp.BizKey || payload.Status != "in_progress" {
		t.Fatalf("start payload = %+v", payload)
	}
	if _, err := time.Parse(time.RFC3339, payload.StartedAt); err != nil {
		t.Fatalf("started_at 不是 RFC3339: %q", payload.StartedAt)
	}

	// 重复开始：409，且不新增 start op。
	w = doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/start", created.Data.ID), nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("重复开始 status = %d, want 409, body = %s", w.Code, w.Body.String())
	}
	if n := countOps(t, db, outbox.EventPackingOrderStart); n != 1 {
		t.Fatalf("start op 行数 = %d, want 1", n)
	}
}

// 存量单没有业务编码：开始动作无法生成上行键，必须明确拒绝（409），
// 本地状态也不能改——否则中心永远收不到这次开始事实。
func TestStartPackingOrder_RejectsMissingCode(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PK-S2", Status: "active"}
	db.Create(&lot)
	legacy := model.PackingOrder{LotID: lot.ID, GradeCode: "A", TargetQuantity: 10, Status: "pending"}
	db.Create(&legacy)
	r := packingOrderRouter(db, "edge-pk-s2")

	w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/start", legacy.ID), nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body = %s", w.Code, w.Body.String())
	}
	var order model.PackingOrder
	db.First(&order, legacy.ID)
	if order.Status != "pending" || order.StartedAt != nil {
		t.Fatalf("存量单被改动: status=%q started_at=%v", order.Status, order.StartedAt)
	}
	if n := countOps(t, db, outbox.EventPackingOrderStart); n != 0 {
		t.Fatalf("start op 行数 = %d, want 0", n)
	}
}

// palletRouter 只跑落垛接口。
func palletRouter(db *gorm.DB, edgeID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	h := &handler{db: db, edgeID: edgeID}
	r := gin.New()
	r.POST("/pallets/complete", h.completePacking)
	return r
}

// 手工补录一垛必须同事务上行：中心只按业务编码认包装单，
// 边端自增 id 不能直接发过去（两端 id 域不同），
// 否则中心要么挂错单，要么永远不知道这垛归属哪张包装单。
func TestCompletePacking_EnqueuesPalletWithOrderCode(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-1", Status: "active"}
	db.Create(&lot)
	code := "PK-edge-plt-01-261130-0001"
	order := model.PackingOrder{Code: &code, LotID: lot.ID, GradeCode: "AA",
		TargetQuantity: 48, Status: "in_progress"}
	db.Create(&order)
	r := palletRouter(db, "edge-plt-01")

	w := doJSON(t, r, http.MethodPost, "/pallets/complete", map[string]any{
		"pallet_code": "PLT-1", "lot_id": lot.ID, "grade_code": "AA",
		"bobbin_count": 12, "layers": 3, "total_weight": 37.5,
		"packing_order_id": order.ID,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var op outbox.Op
	if err := db.Where("event_type = ?", outbox.EventPalletComplete).First(&op).Error; err != nil {
		t.Fatalf("未写 pallet.complete op: %v", err)
	}
	if op.BizKey != "PLT-1" || op.BizRev != 0 {
		t.Fatalf("op biz = %q rev=%d", op.BizKey, op.BizRev)
	}
	var payload struct {
		PalletCode string  `json:"pallet_code"`
		LotCode    string  `json:"lot_code"`
		OrderCode  string  `json:"packing_order_code"`
		Bobbin     int     `json:"bobbin_count"`
		Weight     float64 `json:"total_weight"`
	}
	if err := json.Unmarshal([]byte(op.Payload), &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	if payload.PalletCode != "PLT-1" || payload.LotCode != "LOT-PLT-1" ||
		payload.OrderCode != code || payload.Bobbin != 12 || payload.Weight != 37.5 {
		t.Fatalf("payload = %+v", payload)
	}

	// 本地进度同步累加，且重复提交不重复入队、不重复累加。
	if w := doJSON(t, r, http.MethodPost, "/pallets/complete", map[string]any{
		"pallet_code": "PLT-1", "lot_id": lot.ID, "grade_code": "AA",
		"bobbin_count": 12, "layers": 3, "packing_order_id": order.ID,
	}); w.Code != http.StatusCreated {
		t.Fatalf("幂等重放 status = %d", w.Code)
	}
	var reloaded model.PackingOrder
	db.First(&reloaded, order.ID)
	if reloaded.PackedQuantity != 12 {
		t.Fatalf("packed_quantity = %d, want 12（重放不得二次累加）", reloaded.PackedQuantity)
	}
	if n := countOps(t, db, outbox.EventPalletComplete); n != 1 {
		t.Fatalf("pallet.complete op 行数 = %d, want 1", n)
	}
}

// 落垛必须把本垛丝饼的业务编码一起上行。
//
// 中心只认 code：两端的丝饼自增 id 不同域，发 id 只会把垛关联到别的锭上，
// 而且事后无法发现。只取同一批次、当前在包装工位的锭，数量以本垛锭数为上限，
// 避免上一盘残留或换批时多挂。
func TestCompletePacking_PayloadCarriesBobbinCodes(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-2", Status: "active"}
	db.Create(&lot)
	other := model.Lot{Code: "LOT-PLT-2B", Status: "active"}
	db.Create(&other)

	db.Create(&model.Bobbin{Code: "B-A", LotID: lot.ID, CurrentPosition: "packing"})
	db.Create(&model.Bobbin{Code: "B-B", LotID: lot.ID, CurrentPosition: "packing"})
	// 不在包装工位的、别的批次的、没有编码的锭都不该被带上。
	db.Create(&model.Bobbin{Code: "B-WH", LotID: lot.ID, CurrentPosition: "warehouse"})
	db.Create(&model.Bobbin{Code: "B-OTHER", LotID: other.ID, CurrentPosition: "packing"})
	db.Create(&model.Bobbin{Code: "", LotID: lot.ID, CurrentPosition: "packing"})
	r := palletRouter(db, "edge-plt-02")

	w := doJSON(t, r, http.MethodPost, "/pallets/complete", map[string]any{
		"pallet_code": "PLT-2", "lot_id": lot.ID, "grade_code": "AA",
		"bobbin_count": 2, "layers": 1,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var op outbox.Op
	if err := db.Where("event_type = ?", outbox.EventPalletComplete).First(&op).Error; err != nil {
		t.Fatalf("未写 pallet.complete op: %v", err)
	}
	var payload struct {
		BobbinCodes []string `json:"bobbin_codes"`
	}
	if err := json.Unmarshal([]byte(op.Payload), &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	want := []string{"B-A", "B-B"}
	if len(payload.BobbinCodes) != len(want) ||
		payload.BobbinCodes[0] != want[0] || payload.BobbinCodes[1] != want[1] {
		t.Fatalf("bobbin_codes = %v, want %v", payload.BobbinCodes, want)
	}

	// 手工 payload 里绝不能出现任何跨端 id 字段：中心只认业务编码。
	var raw map[string]any
	if err := json.Unmarshal([]byte(op.Payload), &raw); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	for _, forbidden := range []string{"id", "bobbin_ids"} {
		if v, ok := raw[forbidden]; ok {
			t.Errorf("payload 不应包含 %q 字段，实际 = %v", forbidden, v)
		}
	}
}

// 同一批次连续两垛：第一垛选中的锭必须在自己这一垛里置为已上垛，
// 第二垛即便拿到相同的 code 列表也不能再挂一次——
// 否则同一锭会同时出现在两块栈板上，追溯和库存都会错。
func TestCompletePacking_SecondPalletDoesNotReusePackedBobbins(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-5", Status: "active"}
	db.Create(&lot)
	b1 := model.Bobbin{Code: "B-S1", LotID: lot.ID, CurrentPosition: "packing"}
	b2 := model.Bobbin{Code: "B-S2", LotID: lot.ID, CurrentPosition: "packing"}
	db.Create(&b1)
	db.Create(&b2)
	r := palletRouter(db, "edge-plt-05")

	for _, code := range []string{"PLT-5A", "PLT-5B"} {
		if w := doJSON(t, r, http.MethodPost, "/pallets/complete", map[string]any{
			"pallet_code": code, "lot_id": lot.ID, "grade_code": "AA",
			"bobbin_count": 2, "layers": 1,
		}); w.Code != http.StatusCreated {
			t.Fatalf("%s status = %d, body = %s", code, w.Code, w.Body.String())
		}
	}

	var ops []outbox.Op
	db.Where("event_type = ?", outbox.EventPalletComplete).Order("id").Find(&ops)
	if len(ops) != 2 {
		t.Fatalf("pallet.complete op 数 = %d, want 2", len(ops))
	}
	var first, second struct {
		BobbinCodes []string `json:"bobbin_codes"`
	}
	json.Unmarshal([]byte(ops[0].Payload), &first)
	json.Unmarshal([]byte(ops[1].Payload), &second)
	if len(first.BobbinCodes) != 2 {
		t.Fatalf("第一垛 bobbin_codes = %v, want 2 个", first.BobbinCodes)
	}
	if len(second.BobbinCodes) != 0 {
		t.Fatalf("第二垛不应再挂已上垛的锭，bobbin_codes = %v", second.BobbinCodes)
	}

	// 两个锭只被第一垛占用：状态已上垛，rev 只递增一次（说明第二垛没再改）。
	for _, id := range []int64{b1.ID, b2.ID} {
		var b model.Bobbin
		db.First(&b, id)
		if b.Status != "packed" || b.CurrentPosition != "pallet" {
			t.Errorf("bobbin %d = status %q position %q, want packed/pallet",
				id, b.Status, b.CurrentPosition)
		}
		if b.Rev != 1 {
			t.Errorf("bobbin %d rev = %d, want 1（第二垛不得再改）", id, b.Rev)
		}
	}
}

// 上限是本次上报的锭数：上料扫多了也不能把整批都挂到这一垛上。
func TestCompletePacking_BobbinCodesLimitedByCount(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-3", Status: "active"}
	db.Create(&lot)
	for _, code := range []string{"B-1", "B-2", "B-3"} {
		db.Create(&model.Bobbin{Code: code, LotID: lot.ID, CurrentPosition: "packing"})
	}
	r := palletRouter(db, "edge-plt-03")

	if w := doJSON(t, r, http.MethodPost, "/pallets/complete", map[string]any{
		"pallet_code": "PLT-3", "lot_id": lot.ID, "grade_code": "AA",
		"bobbin_count": 2, "layers": 1,
	}); w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var op outbox.Op
	db.Where("event_type = ?", outbox.EventPalletComplete).First(&op)
	var payload struct {
		BobbinCodes []string `json:"bobbin_codes"`
	}
	json.Unmarshal([]byte(op.Payload), &payload)
	if len(payload.BobbinCodes) != 2 || payload.BobbinCodes[0] != "B-1" || payload.BobbinCodes[1] != "B-2" {
		t.Fatalf("bobbin_codes = %v, want [B-1 B-2]", payload.BobbinCodes)
	}
}

// 没有上料明细时不带 bobbin_codes：中心旧语义是"只记锭数、不建关联"，
// 发空数组会把"确实没有明细"和"带了个空明细"混成两种状态。
func TestCompletePacking_NoPackingBobbinsOmitsCodes(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PLT-4", Status: "active"}
	db.Create(&lot)
	r := palletRouter(db, "edge-plt-04")

	if w := doJSON(t, r, http.MethodPost, "/pallets/complete", map[string]any{
		"pallet_code": "PLT-4", "lot_id": lot.ID, "grade_code": "AA",
		"bobbin_count": 6, "layers": 2,
	}); w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var op outbox.Op
	db.Where("event_type = ?", outbox.EventPalletComplete).First(&op)
	var payload map[string]any
	if err := json.Unmarshal([]byte(op.Payload), &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	if _, ok := payload["bobbin_codes"]; ok {
		t.Fatalf("无上料丝饼时不应带 bobbin_codes: %s", op.Payload)
	}
}

// orderStateRouter 注册领料单/包装单的状态流转接口。
func orderStateRouter(db *gorm.DB, edgeID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	h := &handler{db: db, edgeID: edgeID}
	r := gin.New()
	r.POST("/picking-orders", h.createPickingOrder)
	r.PUT("/picking-orders/:id/start", h.startPickingOrder)
	r.PUT("/picking-orders/:id/complete", h.completePickingOrder)
	r.PUT("/packing-orders/:id/start", h.startPackingOrder)
	r.PUT("/packing-orders/:id/complete", h.completePackingOrder)
	return r
}

// 边端建拣选单：本地生成业务编码，并把建单事实随 outbox 上行。
//
// 没有编码，后续开工/完成就无法跨端对到同一张单；
// payload 只带业务编码（lot_code/warehouse_code），绝不传本地自增 id。
func TestCreatePickingOrder_GeneratesCodeAndEnqueues(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-PICK", Status: "active"}
	db.Create(&lot)
	wh := model.Warehouse{Code: "WH-PICK", Name: "原料库"}
	db.Create(&wh)
	r := orderStateRouter(db, "edge-pick")

	w := doJSON(t, r, http.MethodPost, "/picking-orders", map[string]any{
		"lot_id": lot.ID, "warehouse_id": wh.ID, "grade_code": "AA", "quantity": 12,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("建单 status = %d, body = %s", w.Code, w.Body.String())
	}

	var resp struct {
		Data struct {
			ID   int64   `json:"id"`
			Code *string `json:"code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if resp.Data.Code == nil || *resp.Data.Code == "" {
		t.Fatalf("建单必须生成业务编码，响应 = %s", w.Body.String())
	}

	var op outbox.Op
	if err := db.Where("event_type = ?", outbox.EventPickingOrderCreate).First(&op).Error; err != nil {
		t.Fatalf("建单应产生上行 op: %v", err)
	}
	if op.BizKey != *resp.Data.Code || op.BizRev != 0 {
		t.Fatalf("op = %+v, want biz_key=%s rev=0", op, *resp.Data.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(op.Payload), &payload); err != nil {
		t.Fatalf("payload 解析失败: %v", err)
	}
	if payload["lot_code"] != lot.Code || payload["warehouse_code"] != wh.Code {
		t.Fatalf("payload 应带业务编码而不是本地 id: %s", op.Payload)
	}
}

// TestOrderStateConflict_Returns409 验证状态不符统一返回 409。
//
// 与中心 writeOrderError 口径一致：400 表示"请求本身有问题"，
// 而这里请求完全合法，只是订单状态已经被另一端改过，
// 客户端应刷新后重试，而不是检查自己的请求格式。
func TestOrderStateConflict_Returns409(t *testing.T) {
	db := newPackingOrderTestDB(t)
	lot := model.Lot{Code: "LOT-STATE", Status: "active"}
	db.Create(&lot)
	r := orderStateRouter(db, "edge-state")

	t.Run("picking start twice", func(t *testing.T) {
		code := "JK-STATE-PICK-START"
		po := model.PickingOrder{Code: &code, LotID: lot.ID, Status: "pending"}
		db.Create(&po)

		if w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/picking-orders/%d/start", po.ID), nil); w.Code != http.StatusOK {
			t.Fatalf("首次开始 status = %d, body = %s", w.Code, w.Body.String())
		}
		var op outbox.Op
		if err := db.Where("event_type = ? AND biz_key = ?", outbox.EventPickingOrderStart, code).First(&op).Error; err != nil {
			t.Fatalf("开工应产生上行 op: %v", err)
		}
		if w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/picking-orders/%d/start", po.ID), nil); w.Code != http.StatusConflict {
			t.Fatalf("重复开始 status = %d, want 409, body = %s", w.Code, w.Body.String())
		}
		var n int64
		db.Model(&outbox.Op{}).Where("event_type = ? AND biz_key = ?", outbox.EventPickingOrderStart, code).Count(&n)
		if n != 1 {
			t.Fatalf("重复开始不应重复入队，实际 %d 条", n)
		}
	})

	t.Run("picking complete before start", func(t *testing.T) {
		code := "JK-STATE-PICK-EARLY"
		po := model.PickingOrder{Code: &code, LotID: lot.ID, Status: "pending"}
		db.Create(&po)

		if w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/picking-orders/%d/complete", po.ID), nil); w.Code != http.StatusConflict {
			t.Fatalf("pending 直接完成 status = %d, want 409, body = %s", w.Code, w.Body.String())
		}
		var n int64
		db.Model(&outbox.Op{}).Where("event_type = ?", outbox.EventPickingOrderComplete).Count(&n)
		if n != 0 {
			t.Fatalf("状态冲突不应入队，实际 %d 条", n)
		}
	})

	t.Run("picking complete twice", func(t *testing.T) {
		code := "JK-STATE-PICK-DONE"
		po := model.PickingOrder{Code: &code, LotID: lot.ID, Status: "pending"}
		db.Create(&po)
		doJSON(t, r, http.MethodPut, fmt.Sprintf("/picking-orders/%d/start", po.ID), nil)

		if w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/picking-orders/%d/complete", po.ID), nil); w.Code != http.StatusOK {
			t.Fatalf("首次完成 status = %d, body = %s", w.Code, w.Body.String())
		}
		var op outbox.Op
		if err := db.Where("event_type = ? AND biz_key = ?", outbox.EventPickingOrderComplete, code).First(&op).Error; err != nil {
			t.Fatalf("完成应产生上行 op: %v", err)
		}
		if w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/picking-orders/%d/complete", po.ID), nil); w.Code != http.StatusConflict {
			t.Fatalf("重复完成 status = %d, want 409, body = %s", w.Code, w.Body.String())
		}
		var n int64
		db.Model(&outbox.Op{}).Where("event_type = ? AND biz_key = ?", outbox.EventPickingOrderComplete, code).Count(&n)
		if n != 1 {
			t.Fatalf("重复完成不应重复入队，实际 %d 条", n)
		}
	})

	t.Run("packing start twice", func(t *testing.T) {
		code := "PK-STATE-0001"
		order := model.PackingOrder{Code: &code, LotID: lot.ID, GradeCode: "AA",
			TargetQuantity: 48, Status: "pending"}
		db.Create(&order)

		if w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/start", order.ID), nil); w.Code != http.StatusOK {
			t.Fatalf("首次开始 status = %d, body = %s", w.Code, w.Body.String())
		}
		if w := doJSON(t, r, http.MethodPut, fmt.Sprintf("/packing-orders/%d/start", order.ID), nil); w.Code != http.StatusConflict {
			t.Fatalf("重复开始 status = %d, want 409, body = %s", w.Code, w.Body.String())
		}
	})
}
