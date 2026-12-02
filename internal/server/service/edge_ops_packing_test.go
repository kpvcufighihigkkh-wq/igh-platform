package service

import (
	"testing"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
)

func createOp(t *testing.T, edgeID, code, lotCode string, target int, occurred time.Time) OpsInput {
	t.Helper()
	return OpsInput{
		OpKey:      edgeID + "|packing_order.create|" + code + "|0",
		EventType:  "packing_order.create",
		BizKey:     code,
		BizRev:     0,
		OccurredAt: occurred,
		Payload: mustJSON(t, map[string]any{
			"code":            code,
			"lot_code":        lotCode,
			"grade_code":      "AA",
			"palletizer_id":   13,
			"target_quantity": target,
			"created_at":      occurred.Format(time.RFC3339),
			"status":          "pending",
		}),
	}
}

func completeOp(t *testing.T, edgeID, code string, occurred time.Time) OpsInput {
	t.Helper()
	return OpsInput{
		OpKey:      edgeID + "|packing_order.complete|" + code + "|1",
		EventType:  "packing_order.complete",
		BizKey:     code,
		BizRev:     1,
		OccurredAt: occurred,
		Payload: mustJSON(t, map[string]any{
			"code":         code,
			"completed_at": occurred.Format(time.RFC3339),
			"status":       "completed",
		}),
	}
}

// 中心按 code 幂等落单：batch 到达后恰好一行，批次按 lot_code 解析。
func TestProcessBatch_PackingOrderCreateApplied(t *testing.T) {
	db := opTestDB(t)
	lot := model.Lot{Code: "LOT-C-1", Status: "active"}
	db.Create(&lot)

	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	svc := NewEdgeOpService(db)
	res := svc.ProcessBatch("edge-1", []OpsInput{
		createOp(t, "edge-1", "PK-edge-1-261130-0001", "LOT-C-1", 48, occurred),
	})
	if len(res) != 1 || res[0].Status != OpApplied {
		t.Fatalf("results = %+v", res)
	}

	var order model.PackingOrder
	if err := db.Where("code = ?", "PK-edge-1-261130-0001").First(&order).Error; err != nil {
		t.Fatalf("中心未落单: %v", err)
	}
	if order.Code == nil || *order.Code != "PK-edge-1-261130-0001" {
		t.Fatalf("code = %v", order.Code)
	}
	if order.LotID != lot.ID || order.GradeCode != "AA" || order.TargetQuantity != 48 || order.PalletizerID != 13 {
		t.Fatalf("order = %+v", order)
	}
	if order.Status != "pending" || order.CreatedAt.Unix() != occurred.Unix() {
		t.Fatalf("status/created_at = %q / %v", order.Status, order.CreatedAt)
	}
	if got := res[0].Result["packing_order_id"]; got != float64(order.ID) && got != order.ID {
		t.Fatalf("result = %+v, want packing_order_id=%d", res[0].Result, order.ID)
	}
}

// 同一 op 重复上传（ack 丢失后重传）只回放，不再建第二行。
func TestProcessBatch_PackingOrderCreateReplay(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-C-2", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	in := createOp(t, "edge-2", "PK-edge-2-261130-0001", "LOT-C-2", 48, occurred)

	svc := NewEdgeOpService(db)
	if got := svc.ProcessBatch("edge-2", []OpsInput{in}); got[0].Status != OpApplied {
		t.Fatalf("first = %+v", got)
	}
	if got := svc.ProcessBatch("edge-2", []OpsInput{in}); got[0].Status != OpApplied {
		t.Fatalf("second = %+v", got)
	}

	var n int64
	db.Model(&model.PackingOrder{}).Count(&n)
	if n != 1 {
		t.Fatalf("packing_orders 行数 = %d, want 1", n)
	}
	var ops int64
	db.Model(&model.EdgeOp{}).Count(&ops)
	if ops != 1 {
		t.Fatalf("edge_ops 行数 = %d, want 1", ops)
	}
}

// 不同 op_key 但同一 code、同一业务字段：按 code 幂等回放 applied。
func TestProcessBatch_PackingOrderCreateSameCodeSameFieldsReplay(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-C-3", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	svc := NewEdgeOpService(db)

	first := createOp(t, "edge-3", "PK-edge-3-261130-0001", "LOT-C-3", 48, occurred)
	second := first
	second.OpKey = "edge-other|packing_order.create|PK-edge-3-261130-0001|0"

	if got := svc.ProcessBatch("edge-3", []OpsInput{first}); got[0].Status != OpApplied {
		t.Fatalf("first = %+v", got)
	}
	if got := svc.ProcessBatch("edge-other", []OpsInput{second}); got[0].Status != OpApplied {
		t.Fatalf("second = %+v", got)
	}

	var n int64
	db.Model(&model.PackingOrder{}).Count(&n)
	if n != 1 {
		t.Fatalf("packing_orders 行数 = %d, want 1", n)
	}
}

// 同一 code 但业务字段不同：判 conflict，原行不得被覆盖。
func TestProcessBatch_PackingOrderCreateConflict(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-C-4", Status: "active"})
	db.Create(&model.Lot{Code: "LOT-C-4B", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	svc := NewEdgeOpService(db)

	first := createOp(t, "edge-4", "PK-edge-4-261130-0001", "LOT-C-4", 48, occurred)
	if got := svc.ProcessBatch("edge-4", []OpsInput{first}); got[0].Status != OpApplied {
		t.Fatalf("first = %+v", got)
	}

	// 目标数量不同
	second := createOp(t, "edge-4", "PK-edge-4-261130-0001", "LOT-C-4", 99, occurred)
	second.OpKey = "edge-4|packing_order.create|PK-edge-4-261130-0001|0b"
	if got := svc.ProcessBatch("edge-4", []OpsInput{second}); got[0].Status != OpConflict {
		t.Fatalf("改数量应 conflict, got %+v", got)
	}

	// 批次不同
	third := createOp(t, "edge-4", "PK-edge-4-261130-0001", "LOT-C-4B", 48, occurred)
	third.OpKey = "edge-4|packing_order.create|PK-edge-4-261130-0001|0c"
	if got := svc.ProcessBatch("edge-4", []OpsInput{third}); got[0].Status != OpConflict {
		t.Fatalf("改批次应 conflict, got %+v", got)
	}

	var order model.PackingOrder
	db.Where("code = ?", "PK-edge-4-261130-0001").First(&order)
	if order.TargetQuantity != 48 || order.LotID == 0 {
		t.Fatalf("原行被覆盖: %+v", order)
	}
	var n int64
	db.Model(&model.PackingOrder{}).Count(&n)
	if n != 1 {
		t.Fatalf("packing_orders 行数 = %d, want 1", n)
	}
}

// 批次主数据还没到中心：retryable 且不留 edge_ops，主数据到达后同一 op 可 applied。
func TestProcessBatch_PackingOrderCreateUnknownLotRetryable(t *testing.T) {
	db := opTestDB(t)
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	in := createOp(t, "edge-5", "PK-edge-5-261130-0001", "LOT-LATE", 48, occurred)
	svc := NewEdgeOpService(db)

	got := svc.ProcessBatch("edge-5", []OpsInput{in})
	if !got[0].Retryable || got[0].Status != OpRetryable {
		t.Fatalf("未知批次应 retryable, got %+v", got)
	}
	var n int64
	db.Model(&model.PackingOrder{}).Count(&n)
	if n != 0 {
		t.Fatalf("packing_orders 行数 = %d, want 0", n)
	}
	db.Model(&model.EdgeOp{}).Count(&n)
	if n != 0 {
		t.Fatalf("edge_ops 行数 = %d, want 0（retryable 必须整体回滚）", n)
	}

	// 主数据到达后同一 op 真正执行
	db.Create(&model.Lot{Code: "LOT-LATE", Status: "active"})
	got = svc.ProcessBatch("edge-5", []OpsInput{in})
	if got[0].Status != OpApplied {
		t.Fatalf("批次到达后应 applied, got %+v", got)
	}
	db.Model(&model.PackingOrder{}).Count(&n)
	if n != 1 {
		t.Fatalf("packing_orders 行数 = %d, want 1", n)
	}
}

// 完成先于建单到达：retryable，不写 edge_ops；建单到位后可以继续应用。
func TestProcessBatch_PackingOrderCompleteBeforeCreate(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-C-6", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	code := "PK-edge-6-261130-0001"
	svc := NewEdgeOpService(db)

	got := svc.ProcessBatch("edge-6", []OpsInput{completeOp(t, "edge-6", code, occurred)})
	if !got[0].Retryable {
		t.Fatalf("完成先到应 retryable, got %+v", got)
	}
	var n int64
	db.Model(&model.EdgeOp{}).Count(&n)
	if n != 0 {
		t.Fatalf("edge_ops 行数 = %d, want 0", n)
	}

	if got := svc.ProcessBatch("edge-6", []OpsInput{createOp(t, "edge-6", code, "LOT-C-6", 48, occurred)}); got[0].Status != OpApplied {
		t.Fatalf("create = %+v", got)
	}
	got = svc.ProcessBatch("edge-6", []OpsInput{completeOp(t, "edge-6", code, occurred.Add(time.Hour))})
	if got[0].Status != OpApplied {
		t.Fatalf("create 到位后 complete 应 applied, got %+v", got)
	}

	var order model.PackingOrder
	if err := db.Where("code = ?", code).First(&order).Error; err != nil {
		t.Fatalf("订单不存在: %v", err)
	}
	if order.Status != "completed" || order.CompletedAt == nil {
		t.Fatalf("order = %+v", order)
	}
}

// 重复完成：回放 applied，完成时间不被后到的重传覆盖。
func TestProcessBatch_PackingOrderCompleteReplay(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-C-7", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	code := "PK-edge-7-261130-0001"
	svc := NewEdgeOpService(db)
	svc.ProcessBatch("edge-7", []OpsInput{createOp(t, "edge-7", code, "LOT-C-7", 48, occurred)})

	first := completeOp(t, "edge-7", code, occurred.Add(time.Hour))
	if got := svc.ProcessBatch("edge-7", []OpsInput{first}); got[0].Status != OpApplied {
		t.Fatalf("complete = %+v", got)
	}
	var order model.PackingOrder
	db.Where("code = ?", code).First(&order)
	completedAt := *order.CompletedAt

	// 不同 op_key 的重复完成（例如重装边端后又点了一次）
	second := completeOp(t, "edge-7", code, occurred.Add(5*time.Hour))
	second.OpKey = "edge-7|packing_order.complete|" + code + "|1b"
	if got := svc.ProcessBatch("edge-7", []OpsInput{second}); got[0].Status != OpApplied {
		t.Fatalf("重复完成应 applied, got %+v", got)
	}
	db.Where("code = ?", code).First(&order)
	if !order.CompletedAt.Equal(completedAt) {
		t.Fatalf("完成时间被覆盖: %v -> %v", completedAt, order.CompletedAt)
	}
}

func startOp(t *testing.T, edgeID, code string, occurred time.Time) OpsInput {
	t.Helper()
	return OpsInput{
		OpKey:      edgeID + "|packing_order.start|" + code + "|2",
		EventType:  "packing_order.start",
		BizKey:     code,
		BizRev:     2,
		OccurredAt: occurred,
		Payload: mustJSON(t, map[string]any{
			"code":       code,
			"started_at": occurred.Format(time.RFC3339),
			"status":     "in_progress",
		}),
	}
}

// 中心应用开始事实：pending→in_progress 且写 started_at。
func TestProcessBatch_PackingOrderStartApplied(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-S-1", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	code := "PK-edge-s1-261130-0001"
	svc := NewEdgeOpService(db)

	if got := svc.ProcessBatch("edge-s1", []OpsInput{createOp(t, "edge-s1", code, "LOT-S-1", 48, occurred)}); got[0].Status != OpApplied {
		t.Fatalf("create = %+v", got)
	}
	got := svc.ProcessBatch("edge-s1", []OpsInput{startOp(t, "edge-s1", code, occurred.Add(time.Hour))})
	if len(got) != 1 || got[0].Status != OpApplied {
		t.Fatalf("start = %+v", got)
	}

	var order model.PackingOrder
	if err := db.Where("code = ?", code).First(&order).Error; err != nil {
		t.Fatalf("订单不存在: %v", err)
	}
	if order.Status != "in_progress" || order.StartedAt == nil {
		t.Fatalf("order = %+v，want in_progress 且 started_at 非空", order)
	}
	if order.StartedAt.Unix() != occurred.Add(time.Hour).Unix() {
		t.Fatalf("started_at = %v, want %v", order.StartedAt, occurred.Add(time.Hour))
	}
}

// 重复开始（不同 op_key）只回放 applied，不得把 started_at 改成后到的时间。
func TestProcessBatch_PackingOrderStartReplayKeepsStartedAt(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-S-2", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	code := "PK-edge-s2-261130-0001"
	svc := NewEdgeOpService(db)
	svc.ProcessBatch("edge-s2", []OpsInput{createOp(t, "edge-s2", code, "LOT-S-2", 48, occurred)})

	first := startOp(t, "edge-s2", code, occurred.Add(time.Hour))
	if got := svc.ProcessBatch("edge-s2", []OpsInput{first}); got[0].Status != OpApplied {
		t.Fatalf("start = %+v", got)
	}
	var order model.PackingOrder
	db.Where("code = ?", code).First(&order)
	startedAt := *order.StartedAt

	second := startOp(t, "edge-s2", code, occurred.Add(5*time.Hour))
	second.OpKey = "edge-s2|packing_order.start|" + code + "|2b"
	if got := svc.ProcessBatch("edge-s2", []OpsInput{second}); got[0].Status != OpApplied {
		t.Fatalf("重复开始应 applied, got %+v", got)
	}
	db.Where("code = ?", code).First(&order)
	if !order.StartedAt.Equal(startedAt) {
		t.Fatalf("started_at 被覆盖: %v -> %v", startedAt, order.StartedAt)
	}
}

// 开始先于建单到达：retryable，不写 edge_ops；建单到位后可继续应用。
func TestProcessBatch_PackingOrderStartBeforeCreate(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-S-3", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	code := "PK-edge-s3-261130-0001"
	svc := NewEdgeOpService(db)

	got := svc.ProcessBatch("edge-s3", []OpsInput{startOp(t, "edge-s3", code, occurred)})
	if !got[0].Retryable || got[0].Status != OpRetryable {
		t.Fatalf("开始先到应 retryable, got %+v", got)
	}
	var n int64
	db.Model(&model.EdgeOp{}).Count(&n)
	if n != 0 {
		t.Fatalf("edge_ops 行数 = %d, want 0", n)
	}

	svc.ProcessBatch("edge-s3", []OpsInput{createOp(t, "edge-s3", code, "LOT-S-3", 48, occurred)})
	got = svc.ProcessBatch("edge-s3", []OpsInput{startOp(t, "edge-s3", code, occurred.Add(time.Hour))})
	if got[0].Status != OpApplied {
		t.Fatalf("建单到位后 start 应 applied, got %+v", got)
	}
	var order model.PackingOrder
	db.Where("code = ?", code).First(&order)
	if order.Status != "in_progress" {
		t.Fatalf("status = %q, want in_progress", order.Status)
	}
}

// 已完成订单收到开始事实：只回放 applied，绝不把状态回退成 in_progress。
func TestProcessBatch_PackingOrderStartAfterCompleteKeepsCompleted(t *testing.T) {
	db := opTestDB(t)
	db.Create(&model.Lot{Code: "LOT-S-4", Status: "active"})
	occurred := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	code := "PK-edge-s4-261130-0001"
	svc := NewEdgeOpService(db)
	svc.ProcessBatch("edge-s4", []OpsInput{createOp(t, "edge-s4", code, "LOT-S-4", 48, occurred)})
	svc.ProcessBatch("edge-s4", []OpsInput{completeOp(t, "edge-s4", code, occurred.Add(time.Hour))})

	got := svc.ProcessBatch("edge-s4", []OpsInput{startOp(t, "edge-s4", code, occurred.Add(2*time.Hour))})
	if got[0].Status != OpApplied {
		t.Fatalf("已完成订单收到 start 应回放 applied, got %+v", got)
	}
	var order model.PackingOrder
	db.Where("code = ?", code).First(&order)
	if order.Status != "completed" || order.CompletedAt == nil {
		t.Fatalf("已完成订单被回退: %+v", order)
	}
	if order.StartedAt != nil {
		t.Fatalf("已完成订单不应补写 started_at: %v", order.StartedAt)
	}
}

// 缺 code / lot_code / target<1 是请求本身永久无效，判 dead 而不是无限重试。
func TestProcessBatch_PackingOrderInvalidPayloadDead(t *testing.T) {
	db := opTestDB(t)
	svc := NewEdgeOpService(db)

	cases := []struct {
		name    string
		payload map[string]any
	}{
		{"缺 code", map[string]any{"lot_code": "LOT1", "target_quantity": 10}},
		{"缺 lot_code", map[string]any{"code": "PK-x", "target_quantity": 10}},
		{"target 为 0", map[string]any{"code": "PK-x", "lot_code": "LOT1", "target_quantity": 0}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := OpsInput{
				OpKey:     "dead-" + string(rune('a'+i)),
				EventType: "packing_order.create",
				Payload:   mustJSON(t, tc.payload),
			}
			got := svc.ProcessBatch("edge-dead", []OpsInput{in})
			if got[0].Status != OpDead {
				t.Fatalf("应 dead, got %+v", got)
			}
		})
	}
}
