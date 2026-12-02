package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	edgehandler "github.com/igh-platform/igh-platform/internal/edge/handler"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/edge/plugin/packaging"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
)

// e2ePut 发一个无 body 的 PUT，与 e2ePost 同一套 httptest 写法。
func e2ePut(t *testing.T, r *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, path, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// centerOpResult 是中心 batch 的逐条裁决。
type centerOpResult struct {
	Status    string `json:"status"`
	Retryable bool   `json:"retryable"`
	Error     string `json:"error"`
}

func postCenterOps(t *testing.T, h http.Handler, apiKey, edgeID string, ops []map[string]any) map[string]centerOpResult {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"edge_id": edgeID, "ops": ops})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/edge/ops/batch", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", apiKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("ops/batch status=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Data struct {
			Results []struct {
				OpKey string `json:"op_key"`
				centerOpResult
			} `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 batch 响应失败: %v, body=%s", err, w.Body.String())
	}
	out := make(map[string]centerOpResult, len(body.Data.Results))
	for _, r := range body.Data.Results {
		out[r.OpKey] = r.centerOpResult
	}
	return out
}

func createOpBody(code, lotCode, grade string, target int, at time.Time) map[string]any {
	return map[string]any{
		"code": code, "lot_code": lotCode, "grade_code": grade,
		"palletizer_id": 13, "target_quantity": target,
		"created_at": at.Format(time.RFC3339), "status": "pending",
	}
}

// TestPackingOrder_EndToEnd 走真实链路：
// 边端建单（本地库 + outbox 同事务）→ Flush → 中心幂等落库 → 人工完成 → 中心置完成。
// 同时验证同 code 字段冲突、未知批次 retryable、complete 先到 retryable。
func TestPackingOrder_EndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const edgeID = "edge-pk-e2e"
	const apiKey = "pk-test-key"
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)

	// ---------- 中心 ----------
	center := openE2EDB(t, "pk_center")
	if err := center.AutoMigrate(&model.Lot{}, &model.PackingOrder{}, &model.EdgeOp{}); err != nil {
		t.Fatalf("center migrate: %v", err)
	}
	centerLot := model.Lot{Code: "LOT-PK", Status: "active"}
	if err := center.Create(&centerLot).Error; err != nil {
		t.Fatalf("seed center lot: %v", err)
	}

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
	edge := openE2EDB(t, "pk_edge")
	if err := edge.AutoMigrate(&model.Lot{}, &model.PackingOrder{}, &outbox.Op{}); err != nil {
		t.Fatalf("edge migrate: %v", err)
	}
	edgeLot := model.Lot{Code: "LOT-PK", Status: "active"}
	if err := edge.Create(&edgeLot).Error; err != nil {
		t.Fatalf("seed edge lot: %v", err)
	}

	cfg := &config.EdgeConfig{Edge: config.EdgeSection{
		ID: edgeID, Type: "packaging",
		Server: config.EdgeServer{URL: centerSrv.URL, APIKey: apiKey},
	}}
	cfg.Edge.Line.Code = "L01"
	transport := edgehandler.NewTransport(cfg)
	flusher := outbox.NewFlusher(edge, transport, edgeID)

	packP := &packaging.Plugin{}
	packP.Configure(cfg)
	pr := gin.New()
	packP.RegisterRoutes(pr.Group("/api/v1"), edge)

	flush := func(step string) {
		t.Helper()
		if _, err := flusher.Flush(); err != nil {
			t.Fatalf("%s: flush 失败: %v", step, err)
		}
	}

	// 1) 边端建单：201 + 编码非空，且订单与 create op 同事务落库。
	w := e2ePost(t, pr, "/api/v1/packing-orders", map[string]any{
		"lot_id": edgeLot.ID, "grade_code": "AA", "target_quantity": 48,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("建单 status=%d body=%s", w.Code, w.Body.String())
	}
	var createResp struct {
		Data struct {
			ID     int64   `json:"id"`
			Code   *string `json:"code"`
			Status string  `json:"status"`
		} `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &createResp)
	if createResp.Data.Code == nil || *createResp.Data.Code == "" {
		t.Fatalf("边端订单缺少业务编码: %s", w.Body.String())
	}
	code := *createResp.Data.Code

	var createOps []outbox.Op
	edge.Where("event_type = ?", outbox.EventPackingOrderCreate).Find(&createOps)
	if len(createOps) != 1 {
		t.Fatalf("create op 行数 = %d, want 1", len(createOps))
	}
	createOp := createOps[0]
	if createOp.BizKey != code || createOp.Status != outbox.StatusPending {
		t.Fatalf("create op = %+v", createOp)
	}

	// 2) Flush：中心恰有一行，批次按 lot_code 解析。
	flush("create")
	var centerOrder model.PackingOrder
	if err := center.Where("code = ?", code).First(&centerOrder).Error; err != nil {
		t.Fatalf("中心未落单: %v", err)
	}
	if centerOrder.LotID != centerLot.ID || centerOrder.GradeCode != "AA" || centerOrder.TargetQuantity != 48 {
		t.Fatalf("中心订单字段 = %+v", centerOrder)
	}
	var n int64
	center.Model(&model.PackingOrder{}).Count(&n)
	if n != 1 {
		t.Fatalf("中心 packing_orders 行数 = %d, want 1", n)
	}
	edge.Model(&outbox.Op{}).Where("op_key = ?", createOp.OpKey).Count(&n)
	if n != 0 {
		t.Fatalf("已 applied 的 op 未被删除, 行数 = %d", n)
	}

	// 3) ack 丢失后重传同一条 op：回放 applied，不新增行，outbox 行再次删除。
	if err := outbox.Enqueue(edge, edgeID, outbox.EventPackingOrderCreate, code, 0,
		json.RawMessage(createOp.Payload)); err != nil {
		t.Fatalf("重新入队: %v", err)
	}
	flush("create replay")
	center.Model(&model.PackingOrder{}).Count(&n)
	if n != 1 {
		t.Fatalf("重传后中心 packing_orders 行数 = %d, want 1", n)
	}
	edge.Model(&outbox.Op{}).Where("op_key = ?", createOp.OpKey).Count(&n)
	if n != 0 {
		t.Fatalf("重传后 outbox 行数 = %d, want 0", n)
	}

	// 4) 开始：边端 pending→in_progress 并入队 start（rev=2）。
	//    建单/开工/完成三条事实共用同一业务编码，靠 event_type+rev 派生不同
	//    op_key；start 若与 create 撞 key，中心会把开工当建单回放，
	//    订单就会永远停在 pending。
	w = e2ePut(t, pr, fmt.Sprintf("/api/v1/packing-orders/%d/start", createResp.Data.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("开始 status=%d body=%s", w.Code, w.Body.String())
	}
	var edgeOrder model.PackingOrder
	edge.First(&edgeOrder, createResp.Data.ID)
	if edgeOrder.Status != "in_progress" || edgeOrder.StartedAt == nil {
		t.Fatalf("边端订单未开工: %+v", edgeOrder)
	}
	edgeStartedAt := *edgeOrder.StartedAt

	var startOps []outbox.Op
	edge.Where("event_type = ?", outbox.EventPackingOrderStart).Find(&startOps)
	if len(startOps) != 1 {
		t.Fatalf("start op 行数 = %d, want 1", len(startOps))
	}
	startOp := startOps[0]
	if startOp.BizRev != 2 || startOp.OpKey == createOp.OpKey {
		t.Fatalf("start op = %+v, create op_key = %s", startOp, createOp.OpKey)
	}
	if want := outbox.OpKey(edgeID, outbox.EventPackingOrderStart, code, 2); startOp.OpKey != want {
		t.Fatalf("start op_key = %s, want %s", startOp.OpKey, want)
	}

	// 重复点开始：409 且不新增第二条 start op——重传对中心没有新事实。
	w = e2ePut(t, pr, fmt.Sprintf("/api/v1/packing-orders/%d/start", createResp.Data.ID))
	if w.Code != http.StatusConflict {
		t.Fatalf("重复开始 status=%d, want 409", w.Code)
	}
	edge.Model(&outbox.Op{}).Where("event_type = ?", outbox.EventPackingOrderStart).Count(&n)
	if n != 1 {
		t.Fatalf("重复开始后 start op 行数 = %d, want 1", n)
	}

	flush("start")
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.Status != "in_progress" || centerOrder.StartedAt == nil {
		t.Fatalf("中心订单未开工: %+v", centerOrder)
	}
	// 上行时间按 RFC3339 传输只到秒，按秒比较两端的开工时刻。
	if centerOrder.StartedAt.Unix() != edgeStartedAt.Truncate(time.Second).Unix() {
		t.Fatalf("中心 started_at = %v, want %v", centerOrder.StartedAt, edgeStartedAt)
	}
	centerStartedAt := *centerOrder.StartedAt

	// ack 丢失后按同一 op_key 重传 start：中心已处理过只回放结果，
	// 开工时间必须保持首次值，否则断网重连会把开工时刻往后推。
	if err := outbox.Enqueue(edge, edgeID, outbox.EventPackingOrderStart, code, 2,
		json.RawMessage(startOp.Payload)); err != nil {
		t.Fatalf("重新入队 start: %v", err)
	}
	flush("start replay")
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.Status != "in_progress" || centerOrder.StartedAt == nil ||
		!centerOrder.StartedAt.Equal(centerStartedAt) {
		t.Fatalf("重传 start 后中心订单 = %+v, want started_at=%v", centerOrder, centerStartedAt)
	}

	// 5) 完成：边端本地置 completed，入队 complete；重复点击 409 且不新增 op。
	w = e2ePut(t, pr, fmt.Sprintf("/api/v1/packing-orders/%d/complete", createResp.Data.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("完成 status=%d body=%s", w.Code, w.Body.String())
	}
	edge.First(&edgeOrder, createResp.Data.ID)
	if edgeOrder.Status != "completed" || edgeOrder.CompletedAt == nil {
		t.Fatalf("边端订单 = %+v", edgeOrder)
	}
	var completeOp outbox.Op
	if err := edge.Where("event_type = ?", outbox.EventPackingOrderComplete).First(&completeOp).Error; err != nil {
		t.Fatalf("未写 complete op: %v", err)
	}
	// 完成与开工是两条独立事实：op_key 不能互相覆盖。
	if completeOp.OpKey == startOp.OpKey || completeOp.OpKey == createOp.OpKey {
		t.Fatalf("complete op_key = %s 与 create/start 冲突", completeOp.OpKey)
	}
	w = e2ePut(t, pr, fmt.Sprintf("/api/v1/packing-orders/%d/complete", createResp.Data.ID))
	if w.Code != http.StatusConflict {
		t.Fatalf("重复完成 status=%d, want 409", w.Code)
	}
	edge.Model(&outbox.Op{}).Where("event_type = ?", outbox.EventPackingOrderComplete).Count(&n)
	if n != 1 {
		t.Fatalf("重复完成后 complete op 行数 = %d, want 1", n)
	}

	flush("complete")
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.Status != "completed" || centerOrder.CompletedAt == nil {
		t.Fatalf("中心订单未完成: %+v", centerOrder)
	}
	centerCompletedAt := *centerOrder.CompletedAt

	// 重传 complete 再 flush：完成是终态，只回放，不覆盖首次完成时间。
	if err := outbox.Enqueue(edge, edgeID, outbox.EventPackingOrderComplete, code, 1,
		json.RawMessage(completeOp.Payload)); err != nil {
		t.Fatalf("重新入队 complete: %v", err)
	}
	flush("complete replay")
	// 再空跑一次 flush：没有待上行操作时，中心的两个时间戳一个字都不能变。
	flush("idle")
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.Status != "completed" || centerOrder.StartedAt == nil || centerOrder.CompletedAt == nil {
		t.Fatalf("重复 flush 后中心订单 = %+v", centerOrder)
	}
	if !centerOrder.StartedAt.Equal(centerStartedAt) {
		t.Fatalf("重复 flush 改动了 started_at: %v -> %v", centerStartedAt, centerOrder.StartedAt)
	}
	if !centerOrder.CompletedAt.Equal(centerCompletedAt) {
		t.Fatalf("重复 flush 改动了 completed_at: %v -> %v", centerCompletedAt, centerOrder.CompletedAt)
	}

	// 6) 同 code 不同 target：conflict，中心原行不被覆盖。
	conflictOpKey := "edge-pk-e2e|packing_order.create|" + code + "|9"
	results := postCenterOps(t, centerSrv.Config.Handler, apiKey, "edge-pk-e2e", []map[string]any{{
		"op_key": conflictOpKey, "event_type": "packing_order.create",
		"biz_key": code, "biz_rev": 0,
		"payload": createOpBody(code, "LOT-PK", "AA", 999, occurred),
	}})
	if results[conflictOpKey].Status != "conflict" {
		t.Fatalf("同 code 改 target 应 conflict, got %+v", results[conflictOpKey])
	}
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.TargetQuantity != 48 {
		t.Fatalf("冲突后原行被覆盖: %+v", centerOrder)
	}

	// 7) 未知批次：retryable，不建行、不写 edge_ops；批次到达后同一 op 可 applied。
	missingCode := "PK-edge-pk-e2e-261130-0099"
	missingKey := "edge-pk-e2e|packing_order.create|" + missingCode + "|0"
	missingOp := map[string]any{
		"op_key": missingKey, "event_type": "packing_order.create",
		"biz_key": missingCode, "biz_rev": 0,
		"payload": createOpBody(missingCode, "LOT-LATE", "A", 24, occurred),
	}
	results = postCenterOps(t, centerSrv.Config.Handler, apiKey, "edge-pk-e2e",
		[]map[string]any{missingOp})
	if !results[missingKey].Retryable || results[missingKey].Status != "retryable" {
		t.Fatalf("未知批次应 retryable, got %+v", results[missingKey])
	}
	center.Model(&model.PackingOrder{}).Where("code = ?", missingCode).Count(&n)
	if n != 0 {
		t.Fatalf("未知批次不应建单, 行数 = %d", n)
	}
	center.Model(&model.EdgeOp{}).Where("op_key = ?", missingKey).Count(&n)
	if n != 0 {
		t.Fatalf("retryable 不应留 edge_ops 行, 行数 = %d", n)
	}

	center.Create(&model.Lot{Code: "LOT-LATE", Status: "active"})
	results = postCenterOps(t, centerSrv.Config.Handler, apiKey, "edge-pk-e2e",
		[]map[string]any{missingOp})
	if results[missingKey].Status != "applied" {
		t.Fatalf("批次到达后应 applied, got %+v", results[missingKey])
	}

	// 8) complete 先于 create：retryable 且不写 edge_ops；create 到位后可 applied。
	earlyCode := "PK-edge-pk-e2e-261130-0100"
	completeKey := "edge-pk-e2e|packing_order.complete|" + earlyCode + "|1"
	completeBody := map[string]any{
		"op_key": completeKey, "event_type": "packing_order.complete",
		"biz_key": earlyCode, "biz_rev": 1,
		"payload": map[string]any{
			"code": earlyCode, "completed_at": occurred.Add(time.Hour).Format(time.RFC3339),
			"status": "completed",
		},
	}
	results = postCenterOps(t, centerSrv.Config.Handler, apiKey, "edge-pk-e2e",
		[]map[string]any{completeBody})
	if !results[completeKey].Retryable {
		t.Fatalf("complete 先到应 retryable, got %+v", results[completeKey])
	}
	center.Model(&model.EdgeOp{}).Where("op_key = ?", completeKey).Count(&n)
	if n != 0 {
		t.Fatalf("complete 先到不应留 edge_ops 行, 行数 = %d", n)
	}

	createKey := "edge-pk-e2e|packing_order.create|" + earlyCode + "|0"
	results = postCenterOps(t, centerSrv.Config.Handler, apiKey, "edge-pk-e2e", []map[string]any{{
		"op_key": createKey, "event_type": "packing_order.create",
		"biz_key": earlyCode, "biz_rev": 0,
		"payload": createOpBody(earlyCode, "LOT-PK", "AA", 12, occurred),
	}})
	if results[createKey].Status != "applied" {
		t.Fatalf("create 应 applied, got %+v", results[createKey])
	}
	results = postCenterOps(t, centerSrv.Config.Handler, apiKey, "edge-pk-e2e",
		[]map[string]any{completeBody})
	if results[completeKey].Status != "applied" {
		t.Fatalf("create 到位后 complete 应 applied, got %+v", results[completeKey])
	}
	var early model.PackingOrder
	if err := center.Where("code = ?", earlyCode).First(&early).Error; err != nil {
		t.Fatalf("早到的完成未落到订单: %v", err)
	}
	if early.Status != "completed" {
		t.Fatalf("早到完成后的订单 = %+v", early)
	}
}

// TestPalletComplete_EndToEnd 走完整的手工落垛链路：
// 边端建单（本地库 + outbox 同事务）→ Flush → 中心有单 → 边端 POST /pallets/complete
// → Flush → 中心垛带 packing_order_id 且进度累加 → 重放不重复累加。
//
// 与 PLC 出垛通道（packing_complete 事件）不同，手工补录走 op 通道；
// 两条入口最终都落到中心同一个 processPackingCompleteTx，语义必须一致。
func TestPalletComplete_EndToEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const edgeID = "edge-pallet-e2e"
	const apiKey = "plt-test-key"

	// ---------- 中心 ----------
	center := openE2EDB(t, "plt_center")
	if err := center.AutoMigrate(&model.Lot{}, &model.PackingOrder{},
		&model.Pallet{}, &model.Bobbin{}, &model.PalletBobbin{}, &model.EdgeOp{}); err != nil {
		t.Fatalf("center migrate: %v", err)
	}
	centerLot := model.Lot{Code: "LOT-PLT-E2E", Status: "active"}
	if err := center.Create(&centerLot).Error; err != nil {
		t.Fatalf("seed center lot: %v", err)
	}
	// 中心侧先有与边端同码的丝饼：落垛只按 code 解析，不认跨端 id。
	var centerBobbinIDs []int64
	for _, code := range []string{"B-E2E-1", "B-E2E-2"} {
		b := model.Bobbin{Code: code, LotID: centerLot.ID, CurrentPosition: "packing"}
		if err := center.Create(&b).Error; err != nil {
			t.Fatalf("seed center bobbin: %v", err)
		}
		centerBobbinIDs = append(centerBobbinIDs, b.ID)
	}

	cr := gin.New()
	cr.Group("/api/v1/edge").Use(func(c *gin.Context) {
		if c.GetHeader("X-API-Key") != apiKey {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		c.Next()
	}).POST("/ops/batch", handleEdgeOpsBatch(center))
	centerSrv := httptest.NewServer(cr)
	defer centerSrv.Close()

	// ---------- 边端 ----------
	// 落垛时会回查包装工位的丝饼明细，边端库必须有 bobbins 表。
	edge := openE2EDB(t, "plt_edge")
	if err := edge.AutoMigrate(&model.Lot{}, &model.PackingOrder{},
		&model.Pallet{}, &model.Bobbin{}, &outbox.Op{}); err != nil {
		t.Fatalf("edge migrate: %v", err)
	}
	edgeLot := model.Lot{Code: "LOT-PLT-E2E", Status: "active"}
	if err := edge.Create(&edgeLot).Error; err != nil {
		t.Fatalf("seed edge lot: %v", err)
	}
	// 边端包装工位上有两锭待装：落垛时回查出 code 一起上行。
	for _, code := range []string{"B-E2E-1", "B-E2E-2"} {
		if err := edge.Create(&model.Bobbin{
			Code: code, LotID: edgeLot.ID, CurrentPosition: "packing",
		}).Error; err != nil {
			t.Fatalf("seed edge bobbin: %v", err)
		}
	}

	cfg := &config.EdgeConfig{Edge: config.EdgeSection{
		ID: edgeID, Type: "packaging",
		Server: config.EdgeServer{URL: centerSrv.URL, APIKey: apiKey},
	}}
	cfg.Edge.Line.Code = "L01"
	transport := edgehandler.NewTransport(cfg)
	flusher := outbox.NewFlusher(edge, transport, edgeID)

	packP := &packaging.Plugin{}
	packP.Configure(cfg)
	pr := gin.New()
	packP.RegisterRoutes(pr.Group("/api/v1"), edge)

	flush := func(step string) {
		t.Helper()
		if _, err := flusher.Flush(); err != nil {
			t.Fatalf("%s: flush 失败: %v", step, err)
		}
	}

	// 1) 边端建单并送达中心。
	w := e2ePost(t, pr, "/api/v1/packing-orders", map[string]any{
		"lot_id": edgeLot.ID, "grade_code": "AA", "target_quantity": 48,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("建单 status=%d body=%s", w.Code, w.Body.String())
	}
	var createResp struct {
		Data struct {
			ID   int64   `json:"id"`
			Code *string `json:"code"`
		} `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &createResp)
	if createResp.Data.Code == nil || *createResp.Data.Code == "" {
		t.Fatalf("边端订单缺少业务编码: %s", w.Body.String())
	}
	code := *createResp.Data.Code

	flush("create")
	var centerOrder model.PackingOrder
	if err := center.Where("code = ?", code).First(&centerOrder).Error; err != nil {
		t.Fatalf("中心未落单: %v", err)
	}

	// 2) 边端手工落垛：带 packing_order_id，同事务入队。
	w = e2ePost(t, pr, "/api/v1/pallets/complete", map[string]any{
		"pallet_code": "PLT-E2E-0001", "lot_id": edgeLot.ID, "grade_code": "AA",
		"bobbin_count": 12, "layers": 3, "total_weight": 37.5,
		"packing_order_id": createResp.Data.ID,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("落垛 status=%d body=%s", w.Code, w.Body.String())
	}
	var op outbox.Op
	if err := edge.Where("event_type = ?", outbox.EventPalletComplete).First(&op).Error; err != nil {
		t.Fatalf("未写 pallet.complete op: %v", err)
	}
	// 上行 payload 只带业务编码：手工补录同样不能带跨端 id。
	var edgePayload map[string]any
	if err := json.Unmarshal([]byte(op.Payload), &edgePayload); err != nil {
		t.Fatalf("op payload 解析失败: %v", err)
	}
	for _, forbidden := range []string{"id", "bobbin_ids"} {
		if v, ok := edgePayload[forbidden]; ok {
			t.Errorf("payload 不应包含 %q 字段，实际 = %v", forbidden, v)
		}
	}
	if codes, _ := edgePayload["bobbin_codes"].([]any); len(codes) != 2 {
		t.Fatalf("payload bobbin_codes = %v, want 2 个", edgePayload["bobbin_codes"])
	}

	// 3) Flush：中心垛挂到中心订单 id 上，进度累加。
	flush("pallet")
	var centerPallet model.Pallet
	if err := center.Where("code = ?", "PLT-E2E-0001").First(&centerPallet).Error; err != nil {
		t.Fatalf("中心未落垛: %v", err)
	}
	if centerPallet.PackingOrderID == nil || *centerPallet.PackingOrderID != centerOrder.ID {
		t.Fatalf("中心垛 packing_order_id = %v, want %d", centerPallet.PackingOrderID, centerOrder.ID)
	}
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.PackedQuantity != 12 {
		t.Fatalf("中心 packed_quantity = %d, want 12", centerOrder.PackedQuantity)
	}

	// 3.1) code 解析到中心的真实丝饼 id，并写入 pallet_bobbins。
	var centerLinks []model.PalletBobbin
	if err := center.Where("pallet_id = ?", centerPallet.ID).Order("bobbin_id").Find(&centerLinks).Error; err != nil {
		t.Fatalf("查中心 pallet_bobbins 失败: %v", err)
	}
	if len(centerLinks) != 2 {
		t.Fatalf("中心 pallet_bobbins 行数 = %d, want 2", len(centerLinks))
	}
	for i, id := range centerBobbinIDs {
		if centerLinks[i].BobbinID != id {
			t.Errorf("pallet_bobbins[%d].bobbin_id = %d, want %d", i, centerLinks[i].BobbinID, id)
		}
	}

	// 4) ack 丢失重传同一条 op：中心回放 applied，不重复累加。
	if err := outbox.Enqueue(edge, edgeID, outbox.EventPalletComplete, op.BizKey, op.BizRev,
		json.RawMessage(op.Payload)); err != nil {
		t.Fatalf("重新入队: %v", err)
	}
	flush("pallet replay")
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.PackedQuantity != 12 {
		t.Fatalf("重传后 packed_quantity = %d, want 12", centerOrder.PackedQuantity)
	}

	// 5) 不同 op_key 重复补录同一 pallet_code（手工重复点击/另一台边端）：
	//    业务层按 pallet_code 幂等，仍不二次累加、不新增垛。
	if err := outbox.Enqueue(edge, edgeID, outbox.EventPalletComplete,
		op.BizKey, op.BizRev+1, json.RawMessage(op.Payload)); err != nil {
		t.Fatalf("重复补录入队: %v", err)
	}
	flush("pallet duplicate")
	var palletCount int64
	center.Model(&model.Pallet{}).Where("code = ?", "PLT-E2E-0001").Count(&palletCount)
	if palletCount != 1 {
		t.Fatalf("重复补录后垛行数 = %d, want 1", palletCount)
	}
	center.First(&centerOrder, centerOrder.ID)
	if centerOrder.PackedQuantity != 12 {
		t.Fatalf("重复补录后 packed_quantity = %d, want 12（不得二次累加）", centerOrder.PackedQuantity)
	}
}
