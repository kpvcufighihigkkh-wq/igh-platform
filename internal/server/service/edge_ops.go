package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
)

// 边端手工操作的状态。
const (
	OpApplied    = "applied"
	OpSuperseded = "superseded"
	OpConflict   = "conflict"
	OpDead       = "dead"
	OpRetryable  = "retryable"
	opProcessing = "processing"
)

// errOpRetryable 是内部信号：本次应用应整体回滚（不留下 edge_ops 行），
// 让边端在业务键就绪后重试时还能真正执行一次。
var errOpRetryable = errors.New("edge op retryable")

// OpsInput 是中心接收到的单条操作。
type OpsInput struct {
	OpKey      string
	EventType  string
	BizKey     string
	BizRev     int64
	OccurredAt time.Time
	Payload    json.RawMessage
}

// OpOutcome 是对单条操作的裁决。
type OpOutcome struct {
	OpKey     string         `json:"op_key"`
	Status    string         `json:"status"`
	Retryable bool           `json:"retryable"`
	Result    map[string]any `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// applyOutcome 是 apply 内部结果，Retryable 决定事务是否整体回滚。
type applyOutcome struct {
	Status    string
	Retryable bool
	Result    map[string]any
	Error     string
}

func appliedOutcome(result map[string]any) applyOutcome {
	return applyOutcome{Status: OpApplied, Result: result}
}
func supersededOutcome(result map[string]any) applyOutcome {
	return applyOutcome{Status: OpSuperseded, Result: result}
}
func conflictOutcome(msg string) applyOutcome {
	return applyOutcome{Status: OpConflict, Error: msg}
}

// deadOutcome 表示请求本身永久无效（缺字段/类型未知/时间格式错），
// 与"状态冲突"区分开：前者重试一万次也不会成功，后者需要现场核对状态。
func deadOutcome(msg string) applyOutcome {
	return applyOutcome{Status: OpDead, Error: msg}
}
func retryableOutcome(msg string) applyOutcome {
	return applyOutcome{Status: OpRetryable, Retryable: true, Error: msg}
}

// EdgeOpService 处理边端手工操作上行。
//
// 中心是主数据源，边端是现场事实源：中心只按白名单写入可写列，
// 并且用「业务基础版本 + 状态校验」裁决，不用接收时间/边端时钟。
type EdgeOpService struct {
	db *gorm.DB
}

func NewEdgeOpService(db *gorm.DB) *EdgeOpService {
	return &EdgeOpService{db: db}
}

// ProcessBatch 按数组顺序串行处理，保证同一行的 op 有先后语义。
func (s *EdgeOpService) ProcessBatch(edgeID string, ops []OpsInput) []OpOutcome {
	out := make([]OpOutcome, 0, len(ops))
	for _, in := range ops {
		out = append(out, s.processOne(edgeID, in))
	}
	return out
}

// ListDead 返回该边端被判定为 dead 的操作，供管理端排查。
func (s *EdgeOpService) ListDead(edgeID string, limit int) ([]model.EdgeOp, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := s.db.Where("status IN ?", []string{OpConflict, OpDead})
	if edgeID != "" {
		q = q.Where("edge_id = ?", edgeID)
	}
	var rows []model.EdgeOp
	err := q.Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

func (s *EdgeOpService) processOne(edgeID string, in OpsInput) OpOutcome {
	// 已处理过：直接回放结果，不做二次副作用。
	var existing model.EdgeOp
	err := s.db.Where("edge_id = ? AND op_key = ?", edgeID, in.OpKey).First(&existing).Error
	if err == nil {
		return replayOutcome(existing)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return OpOutcome{OpKey: in.OpKey, Status: OpRetryable, Retryable: true, Error: err.Error()}
	}

	now := time.Now()
	occurred := in.OccurredAt
	if occurred.IsZero() {
		occurred = now
	}
	rec := model.EdgeOp{
		EdgeID:     edgeID,
		OpKey:      in.OpKey,
		EventType:  in.EventType,
		BizKey:     in.BizKey,
		BizRev:     in.BizRev,
		Status:     opProcessing,
		OccurredAt: occurred,
		ReceivedAt: now,
	}

	var outcome applyOutcome
	txErr := s.db.Transaction(func(tx *gorm.DB) error {
		// 先占位：唯一索引在业务写之前挡住并发重复，避免两次副作用。
		if err := tx.Create(&rec).Error; err != nil {
			return err
		}
		outcome = s.apply(tx, edgeID, in)
		if outcome.Retryable {
			// 整体回滚：edge_ops 占位一并撤销，等业务键就绪后可再次真正执行。
			return errOpRetryable
		}
		rec.Status = outcome.Status
		rec.Error = outcome.Error
		if outcome.Result != nil {
			if b, err := json.Marshal(outcome.Result); err == nil {
				rec.ResultJSON = string(b)
			}
		}
		done := time.Now()
		rec.ProcessedAt = &done
		return tx.Save(&rec).Error
	})

	if txErr == nil {
		return OpOutcome{OpKey: in.OpKey, Status: outcome.Status, Result: outcome.Result, Error: outcome.Error}
	}
	if errors.Is(txErr, errOpRetryable) {
		return OpOutcome{OpKey: in.OpKey, Status: OpRetryable, Retryable: true, Error: outcome.Error}
	}

	// 占位插入失败：可能是并发下的重复 op，重查回放；否则按可重试处理。
	var again model.EdgeOp
	if e := s.db.Where("edge_id = ? AND op_key = ?", edgeID, in.OpKey).First(&again).Error; e == nil {
		return replayOutcome(again)
	}
	logger.L.Warnw("edge op apply failed", "edge", edgeID, "op_key", in.OpKey, "error", txErr)
	return OpOutcome{OpKey: in.OpKey, Status: OpRetryable, Retryable: true, Error: txErr.Error()}
}

func replayOutcome(rec model.EdgeOp) OpOutcome {
	out := OpOutcome{OpKey: rec.OpKey, Status: rec.Status, Error: rec.Error}
	if rec.ResultJSON != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(rec.ResultJSON), &m); err == nil {
			out.Result = m
		}
	}
	return out
}

func (s *EdgeOpService) apply(tx *gorm.DB, edgeID string, in OpsInput) applyOutcome {
	switch in.EventType {
	case "sorting.set":
		return s.applySorting(tx, in)
	case "weighing.set":
		return s.applyWeighing(tx, in)
	case "trolley.load":
		return s.applyTrolleyLoad(tx, edgeID, in)
	case "warehouse.in":
		return s.applyWarehouseIn(tx, in)
	case "warehouse.out":
		return s.applyWarehouseOut(tx, in)
	case "packing_order.create":
		return s.applyPackingOrderCreate(tx, in)
	case "packing_order.start":
		return s.applyPackingOrderStart(tx, in)
	case "packing_order.complete":
		return s.applyPackingOrderComplete(tx, in)
	case "picking_order.create":
		return s.applyPickingOrderCreate(tx, in)
	case "picking_order.start":
		return s.applyPickingOrderStart(tx, in)
	case "picking_order.complete":
		return s.applyPickingOrderComplete(tx, in)
	case "pallet.complete":
		return s.applyPalletComplete(tx, in)
	default:
		return deadOutcome("unknown event_type: " + in.EventType)
	}
}

// --- 判级 ---

func (s *EdgeOpService) applySorting(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		BobbinCode string `json:"bobbin_code"`
		Grade      string `json:"grade"`
		DefectCode string `json:"defect_code"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	if p.BobbinCode == "" || p.Grade == "" {
		return deadOutcome("bobbin_code/grade required")
	}

	var b model.Bobbin
	if err := tx.Where("code = ?", p.BobbinCode).First(&b).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("bobbin not found: " + p.BobbinCode)
		}
		return retryableOutcome(err.Error())
	}
	if in.BizRev < b.Rev {
		return supersededOutcome(map[string]any{
			"rev": b.Rev, "sorting_grade": b.SortingGrade, "final_grade": b.FinalGrade,
		})
	}

	newRev := b.Rev + 1
	updates := map[string]any{
		"sorting_grade":    p.Grade,
		"current_position": "sorting",
		"rev":              newRev,
	}
	// 白名单：defect_code 是允许边端写的列；其它列一律不动。
	if p.DefectCode != "" {
		updates["defect_code"] = p.DefectCode
	}
	if err := tx.Model(&model.Bobbin{}).Where("id = ?", b.ID).Updates(updates).Error; err != nil {
		return retryableOutcome(err.Error())
	}
	if err := NewQualityService(tx).RecomputeFinalGrade(b.ID); err != nil {
		return retryableOutcome(err.Error())
	}
	var after model.Bobbin
	tx.Select("final_grade").First(&after, b.ID)
	return appliedOutcome(map[string]any{
		"rev":           newRev,
		"sorting_grade": p.Grade,
		"final_grade":   after.FinalGrade,
	})
}

// --- 称重 ---

func (s *EdgeOpService) applyWeighing(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		BobbinCode string  `json:"bobbin_code"`
		Weight     float64 `json:"weight"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	if p.BobbinCode == "" {
		return deadOutcome("bobbin_code required")
	}

	var b model.Bobbin
	if err := tx.Where("code = ?", p.BobbinCode).First(&b).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("bobbin not found: " + p.BobbinCode)
		}
		return retryableOutcome(err.Error())
	}
	if in.BizRev < b.Rev {
		return supersededOutcome(map[string]any{
			"rev": b.Rev, "weight_grade": b.WeightGrade, "final_grade": b.FinalGrade,
		})
	}

	quality := NewQualityService(tx)
	weightGrade := quality.EvaluateWeightGrade(b.LotID, p.Weight)
	newRev := b.Rev + 1
	if err := tx.Model(&model.Bobbin{}).Where("id = ?", b.ID).Updates(map[string]any{
		"weight":       p.Weight,
		"weight_grade": weightGrade,
		"rev":          newRev,
	}).Error; err != nil {
		return retryableOutcome(err.Error())
	}
	if err := quality.RecomputeFinalGrade(b.ID); err != nil {
		return retryableOutcome(err.Error())
	}
	var after model.Bobbin
	tx.Select("final_grade").First(&after, b.ID)
	return appliedOutcome(map[string]any{
		"rev":          newRev,
		"weight":       p.Weight,
		"weight_grade": weightGrade,
		"final_grade":  after.FinalGrade,
	})
}

// --- 装车 ---

func (s *EdgeOpService) applyTrolleyLoad(tx *gorm.DB, edgeID string, in OpsInput) applyOutcome {
	var p struct {
		Number   int    `json:"number"`
		RFID     string `json:"rfid"`
		LotCode  string `json:"lot_code"`
		LineCode string `json:"line_code"`
		Doffings []struct {
			WinderName string `json:"winder_name"`
			DoffNo     int    `json:"doff_no"`
			EndTime    string `json:"end_time"`
		} `json:"doffings"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	if p.Number <= 0 {
		return deadOutcome("number required")
	}
	if len(p.Doffings) == 0 {
		return deadOutcome("doffings required")
	}

	// 同车号二次装车允许并入已有车：现场一趟装不完、卸完再装同批货
	// 都是常态。是否冲突交给 LoadTrolley 判定——只有车号与 RFID
	// 指向不同车时才交人工核对。

	var line model.ProductionLine
	if err := tx.Where("code = ?", p.LineCode).First(&line).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("line not found: " + p.LineCode)
		}
		return retryableOutcome(err.Error())
	}

	var lotID int64
	if p.LotCode != "" {
		var lot model.Lot
		if err := tx.Where("code = ?", p.LotCode).First(&lot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return retryableOutcome("lot not found: " + p.LotCode)
			}
			return retryableOutcome(err.Error())
		}
		lotID = lot.ID
	}

	// 落筒自然键：中心与边端 id 不同域，只能用 line+winder+doff_no+end_time 解析。
	ids := make([]int64, 0, len(p.Doffings))
	for _, d := range p.Doffings {
		endTime, err := time.Parse(time.RFC3339, d.EndTime)
		if err != nil {
			return deadOutcome("invalid doffing end_time: " + d.EndTime)
		}
		var df model.Doffing
		err = tx.Where("line_id = ? AND winder_name = ? AND doff_no = ? AND end_time = ?",
			line.ID, d.WinderName, d.DoffNo, endTime).First(&df).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return retryableOutcome(fmt.Sprintf("doffing not found: %s #%d @%s",
					d.WinderName, d.DoffNo, d.EndTime))
			}
			return retryableOutcome(err.Error())
		}
		ids = append(ids, df.ID)
	}

	// 装载位置查表来自现场配置：与 dispatcher 一样注入几何提供方，
	// 否则人工装车会只改位置、不写 place（两者对外的结果不一致）。
	prod := NewProductionService(tx)
	prod.SetGeometry(NewSiteGeometry(tx))
	trolley, err := prod.LoadTrolley(edgeID, p.Number, p.RFID, lotID, line.ID, ids)
	if err != nil {
		// 身份矛盾与"没有可装丝饼"都需要现场看一眼，重试不会自行变好。
		if errors.Is(err, ErrTrolleyIdentityConflict) || errors.Is(err, ErrTrolleyNoBobbins) {
			return conflictOutcome(err.Error())
		}
		return retryableOutcome(err.Error())
	}
	return appliedOutcome(map[string]any{
		"trolley_id": trolley.ID,
		"number":     p.Number,
	})
}

// --- 仓库出入库 ---

func (s *EdgeOpService) applyWarehouseIn(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		WarehouseCode string `json:"warehouse_code"`
		Row           int    `json:"row"`
		Col           int    `json:"col"`
		Layer         int    `json:"layer"`
		OccupantType  string `json:"occupant_type"`
		OccupantCode  string `json:"occupant_code"`
		LotCode       string `json:"lot_code"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	if p.WarehouseCode == "" || p.Row <= 0 || p.Col <= 0 || p.Layer <= 0 {
		return deadOutcome("warehouse_code/row/col/layer required")
	}

	wh, slot, out := s.locateSlot(tx, p.WarehouseCode, p.Row, p.Col, p.Layer)
	if out != nil {
		return *out
	}
	if in.BizRev < slot.Rev {
		return supersededOutcome(map[string]any{
			"rev": slot.Rev, "status": slot.Status, "occupant_code": slot.OccupantCode,
		})
	}
	if slot.Status != "empty" && slot.Status != "reserved" {
		return conflictOutcome(fmt.Sprintf("slot %d-%d-%d is %s", p.Row, p.Col, p.Layer, slot.Status))
	}

	occupantID, occOut := resolveOccupant(tx, p.OccupantType, p.OccupantCode)
	if occOut != nil {
		return *occOut
	}
	var lotID int64
	if p.LotCode != "" {
		var lot model.Lot
		if err := tx.Where("code = ?", p.LotCode).First(&lot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return retryableOutcome("lot not found: " + p.LotCode)
			}
			return retryableOutcome(err.Error())
		}
		lotID = lot.ID
	}

	if err := NewWarehouseService(tx).Inbound(wh.Code, p.Row, p.Col, p.Layer,
		p.OccupantType, occupantID, lotID, p.OccupantCode); err != nil {
		if strings.Contains(err.Error(), "cannot inbound") {
			return conflictOutcome(err.Error())
		}
		return retryableOutcome(err.Error())
	}
	var after model.WarehouseSlot
	tx.First(&after, slot.ID)
	return appliedOutcome(map[string]any{
		"slot_id":       after.ID,
		"rev":           after.Rev,
		"status":        after.Status,
		"occupant_code": after.OccupantCode,
	})
}

func (s *EdgeOpService) applyWarehouseOut(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		WarehouseCode string `json:"warehouse_code"`
		Row           int    `json:"row"`
		Col           int    `json:"col"`
		Layer         int    `json:"layer"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	if p.WarehouseCode == "" || p.Row <= 0 || p.Col <= 0 || p.Layer <= 0 {
		return deadOutcome("warehouse_code/row/col/layer required")
	}

	wh, slot, out := s.locateSlot(tx, p.WarehouseCode, p.Row, p.Col, p.Layer)
	if out != nil {
		return *out
	}
	if in.BizRev < slot.Rev {
		return supersededOutcome(map[string]any{
			"rev": slot.Rev, "status": slot.Status,
		})
	}
	if slot.Status != "occupied" {
		return conflictOutcome(fmt.Sprintf("slot %d-%d-%d is %s", p.Row, p.Col, p.Layer, slot.Status))
	}

	if err := NewWarehouseService(tx).Outbound(wh.Code, p.Row, p.Col, p.Layer); err != nil {
		if strings.Contains(err.Error(), "cannot outbound") {
			return conflictOutcome(err.Error())
		}
		return retryableOutcome(err.Error())
	}
	var after model.WarehouseSlot
	tx.First(&after, slot.ID)
	return appliedOutcome(map[string]any{
		"slot_id": after.ID,
		"rev":     after.Rev,
		"status":  after.Status,
	})
}

func (s *EdgeOpService) locateSlot(tx *gorm.DB, warehouseCode string, row, col, layer int) (*model.Warehouse, *model.WarehouseSlot, *applyOutcome) {
	var wh model.Warehouse
	if err := tx.Where("code = ?", warehouseCode).First(&wh).Error; err != nil {
		out := retryableOutcome("warehouse not found: " + warehouseCode)
		return nil, nil, &out
	}
	var slot model.WarehouseSlot
	if err := tx.Where("warehouse_id = ? AND row_no = ? AND col_no = ? AND layer_no = ?",
		wh.ID, row, col, layer).First(&slot).Error; err != nil {
		out := retryableOutcome(fmt.Sprintf("slot %d-%d-%d not found", row, col, layer))
		return nil, nil, &out
	}
	return &wh, &slot, nil
}

// resolveOccupant 把业务编码解析成本端 occupant_id。
//
// 只查、不创建：主数据没到中心时返回 retryable，绝不自动造一条栈板/料车。
func resolveOccupant(tx *gorm.DB, typ, code string) (int64, *applyOutcome) {
	code = strings.TrimSpace(code)
	if code == "" {
		out := deadOutcome("occupant_code required")
		return 0, &out
	}
	switch typ {
	case "pallet":
		var pal model.Pallet
		if err := tx.Where("code = ?", code).First(&pal).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				out := retryableOutcome("pallet not found: " + code)
				return 0, &out
			}
			out := retryableOutcome(err.Error())
			return 0, &out
		}
		return pal.ID, nil
	case "trolley":
		var tr model.Trolley
		if n, err := strconv.Atoi(code); err == nil {
			if err := tx.Where("number = ?", n).Order("id DESC").First(&tr).Error; err == nil {
				return tr.ID, nil
			}
		}
		// 列名是 rf_id：写成 rfid 时 SQLite 报错被忽略、PostgreSQL 整事务中止。
		if err := tx.Where("rf_id = ?", code).Order("id DESC").First(&tr).Error; err == nil {
			return tr.ID, nil
		}
		out := retryableOutcome("trolley not found: " + code)
		return 0, &out
	default:
		out := deadOutcome("unknown occupant_type: " + typ)
		return 0, &out
	}
}

// --- 包装单 ---

// applyPackingOrderCreate 按业务编码幂等落一张包装单。
//
// 跨端只认 code + lot_code 这类业务键，绝不收边端自增 id：
// 两端 id 不同域，传过来只能写错关联。批次主数据没到中心时 retryable，
// 不猜批次——猜错会把订单挂到别的批号上，追溯时无法发现。
func (s *EdgeOpService) applyPackingOrderCreate(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		Code           string `json:"code"`
		LotCode        string `json:"lot_code"`
		GradeCode      string `json:"grade_code"`
		PalletizerID   int64  `json:"palletizer_id"`
		TargetQuantity int    `json:"target_quantity"`
		CreatedAt      string `json:"created_at"`
		Status         string `json:"status"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	code := strings.TrimSpace(p.Code)
	lotCode := strings.TrimSpace(p.LotCode)
	if code == "" || lotCode == "" || p.TargetQuantity < 1 {
		return deadOutcome("code/lot_code/target_quantity required")
	}

	var lot model.Lot
	if err := tx.Where("code = ?", lotCode).First(&lot).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("lot not found: " + lotCode)
		}
		return retryableOutcome(err.Error())
	}

	// 按 code 先查重：同一单号的建单事实只允许存在一次。
	var existing model.PackingOrder
	err := tx.Where("code = ?", code).First(&existing).Error
	if err == nil {
		if existing.LotID != lot.ID || existing.GradeCode != p.GradeCode ||
			existing.TargetQuantity != p.TargetQuantity {
			return conflictOutcome(fmt.Sprintf(
				"packing order %s already exists with different lot/grade/target", code))
		}
		return appliedOutcome(map[string]any{"packing_order_id": existing.ID, "code": code})
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return retryableOutcome(err.Error())
	}

	createdAt := time.Now()
	if p.CreatedAt != "" {
		ts, err := time.Parse(time.RFC3339, p.CreatedAt)
		if err != nil {
			return deadOutcome("invalid created_at: " + p.CreatedAt)
		}
		createdAt = ts
	}

	order := model.PackingOrder{
		Code:           &code,
		LotID:          lot.ID,
		GradeCode:      p.GradeCode,
		PalletizerID:   p.PalletizerID,
		TargetQuantity: p.TargetQuantity,
		PackedQuantity: 0,
		// 建单只落 pending：建完即完成是两次事实，必须走 complete 分支。
		Status:    "pending",
		CreatedAt: createdAt,
	}
	if err := tx.Create(&order).Error; err != nil {
		if isDuplicateKey(err) {
			// 并发下另一条同 code 的 op 先插入：回滚重试，届时走"已存在"比较字段。
			return retryableOutcome("packing order create raced on code " + code)
		}
		return retryableOutcome(err.Error())
	}
	return appliedOutcome(map[string]any{"packing_order_id": order.ID, "code": code})
}

// applyPackingOrderStart 把订单置为在制。
//
// 与 complete 一样允许先于 create 到达（retryable，不写 edge_ops）：
// 三条事实共用一条 outbox，重装/重传后不保证顺序，只能"订单不存在就等"。
// 已完成订单收到 start 只回放 applied：完成是终态，晚到的开工事实
// 不能把状态回退成 in_progress，否则进度与完成时间都会失去意义。
func (s *EdgeOpService) applyPackingOrderStart(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		Code      string `json:"code"`
		StartedAt string `json:"started_at"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	code := strings.TrimSpace(p.Code)
	if code == "" {
		return deadOutcome("code required")
	}

	var order model.PackingOrder
	if err := tx.Where("code = ?", code).First(&order).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("packing order not found: " + code)
		}
		return retryableOutcome(err.Error())
	}
	if order.Status == "completed" {
		return appliedOutcome(map[string]any{
			"packing_order_id": order.ID, "code": code, "status": "completed",
		})
	}
	if order.Status == "in_progress" {
		// 已开工即事实，重复开始不覆盖首次开工时间。
		return appliedOutcome(map[string]any{
			"packing_order_id": order.ID, "code": code, "status": "in_progress",
		})
	}

	startedAt := time.Now()
	if p.StartedAt != "" {
		ts, err := time.Parse(time.RFC3339, p.StartedAt)
		if err != nil {
			return deadOutcome("invalid started_at: " + p.StartedAt)
		}
		startedAt = ts
	}
	// 条件更新兜住并发：期间若被 complete 抢先，这里不能把状态写回去。
	res := tx.Model(&model.PackingOrder{}).
		Where("id = ? AND status = ?", order.ID, "pending").
		Updates(map[string]any{"status": "in_progress", "started_at": startedAt})
	if res.Error != nil {
		return retryableOutcome(res.Error.Error())
	}
	if res.RowsAffected == 0 {
		// 被并发的 complete 抢先：回放实际状态，不谎报 in_progress。
		var after model.PackingOrder
		if err := tx.Select("id", "status").First(&after, order.ID).Error; err != nil {
			return retryableOutcome(err.Error())
		}
		return appliedOutcome(map[string]any{
			"packing_order_id": after.ID, "code": code, "status": after.Status,
		})
	}
	return appliedOutcome(map[string]any{
		"packing_order_id": order.ID, "code": code, "status": "in_progress",
	})
}

// applyPackingOrderComplete 置订单完成。
//
// 允许 complete 先于 create 到达（retryable，不写 edge_ops）：
// 包络顺序由边端 outbox 的 id 顺序保证，但重装/重传后不保证，
// 以"订单不存在就等"处理，比丢弃更符合至少一次投递的语义。
func (s *EdgeOpService) applyPackingOrderComplete(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		Code        string `json:"code"`
		CompletedAt string `json:"completed_at"`
		Status      string `json:"status"`
		// PackedQuantity 是边端本地的累计完成数。人工结束时边端知道最终值，
		// 而中心可能因为历史栈板走的是旧通道而没有累加过。
		// 用指针区分"没带"与"带了 0"：没带就不动，带了才对齐。
		PackedQuantity *int `json:"packed_quantity"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	code := strings.TrimSpace(p.Code)
	if code == "" {
		return deadOutcome("code required")
	}

	var order model.PackingOrder
	if err := tx.Where("code = ?", code).First(&order).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("packing order not found: " + code)
		}
		return retryableOutcome(err.Error())
	}
	if order.Status == "completed" {
		// 已完成即事实，重复完成只回放，不覆盖首次完成时间。
		return appliedOutcome(map[string]any{
			"packing_order_id": order.ID, "code": code, "status": "completed",
		})
	}

	completedAt := time.Now()
	if p.CompletedAt != "" {
		ts, err := time.Parse(time.RFC3339, p.CompletedAt)
		if err != nil {
			return deadOutcome("invalid completed_at: " + p.CompletedAt)
		}
		completedAt = ts
	}
	updates := map[string]any{"status": "completed", "completed_at": completedAt}
	// 只补齐到边端的最终值，不覆盖比它更大的中心计数：
	// 栈板事件可能先到、把进度累加得更高，那是真实发生的垛数。
	if p.PackedQuantity != nil && *p.PackedQuantity > order.PackedQuantity {
		updates["packed_quantity"] = *p.PackedQuantity
	}
	if err := tx.Model(&model.PackingOrder{}).Where("id = ?", order.ID).
		Updates(updates).Error; err != nil {
		return retryableOutcome(err.Error())
	}
	return appliedOutcome(map[string]any{
		"packing_order_id": order.ID, "code": code, "status": "completed",
	})
}

// --- 拣选单 ---
//
// 与包装单同一套跨端约定：只认业务编码，不收边端自增 id；
// 建单/开工/完成是三条独立事实，靠 biz_rev 落到不同 op_key。
// 中心的下行同步也会把编码带给边端，因此"中心建单、边端执行"这条主链路
// 与"边端离线建单"共用同一套幂等逻辑。

// applyPickingOrderCreate 按业务编码幂等落一张拣选单。
func (s *EdgeOpService) applyPickingOrderCreate(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		Code          string `json:"code"`
		LotCode       string `json:"lot_code"`
		WarehouseCode string `json:"warehouse_code"`
		GradeCode     string `json:"grade_code"`
		Quantity      int    `json:"quantity"`
		CreatedAt     string `json:"created_at"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	code := strings.TrimSpace(p.Code)
	lotCode := strings.TrimSpace(p.LotCode)
	if code == "" || lotCode == "" || p.Quantity < 1 {
		return deadOutcome("code/lot_code/quantity required")
	}

	var lot model.Lot
	if err := tx.Where("code = ?", lotCode).First(&lot).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("lot not found: " + lotCode)
		}
		return retryableOutcome(err.Error())
	}

	var warehouseID int64
	if wc := strings.TrimSpace(p.WarehouseCode); wc != "" {
		var wh model.Warehouse
		if err := tx.Where("code = ?", wc).First(&wh).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return retryableOutcome("warehouse not found: " + wc)
			}
			return retryableOutcome(err.Error())
		}
		warehouseID = wh.ID
	}

	var existing model.PickingOrder
	err := tx.Where("code = ?", code).First(&existing).Error
	if err == nil {
		// 同一编码的建单事实只允许存在一份；字段不一致说明两端各建了一张单，
		// 静默取其一会让另一端的开工/完成对到错误的批次或仓库上。
		if existing.LotID != lot.ID || existing.WarehouseID != warehouseID ||
			existing.GradeCode != p.GradeCode || existing.Quantity != p.Quantity {
			return conflictOutcome(fmt.Sprintf(
				"picking order %s already exists with different lot/warehouse/grade/quantity", code))
		}
		return appliedOutcome(map[string]any{"picking_order_id": existing.ID, "code": code})
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return retryableOutcome(err.Error())
	}

	createdAt := time.Now()
	if p.CreatedAt != "" {
		ts, err := time.Parse(time.RFC3339, p.CreatedAt)
		if err != nil {
			return deadOutcome("invalid created_at: " + p.CreatedAt)
		}
		createdAt = ts
	}

	order := model.PickingOrder{
		Code:        &code,
		LotID:       lot.ID,
		WarehouseID: warehouseID,
		GradeCode:   p.GradeCode,
		Quantity:    p.Quantity,
		// 建单只落 pending：建完即完成是两次事实，必须走 complete 分支。
		Status:    "pending",
		CreatedAt: createdAt,
	}
	if err := tx.Create(&order).Error; err != nil {
		if isDuplicateKey(err) {
			return retryableOutcome("picking order create raced on code " + code)
		}
		return retryableOutcome(err.Error())
	}
	return appliedOutcome(map[string]any{"picking_order_id": order.ID, "code": code})
}

// applyPickingOrderStart 把拣选单置为在制。
//
// 与包装单一致：允许先于建单到达（retryable），已完成收到 start 只回放，
// 不把终态回退成 in_progress。
func (s *EdgeOpService) applyPickingOrderStart(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		Code      string `json:"code"`
		StartedAt string `json:"started_at"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	code := strings.TrimSpace(p.Code)
	if code == "" {
		return deadOutcome("code required")
	}

	var order model.PickingOrder
	if err := tx.Where("code = ?", code).First(&order).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("picking order not found: " + code)
		}
		return retryableOutcome(err.Error())
	}
	if order.Status == "completed" {
		return appliedOutcome(map[string]any{
			"picking_order_id": order.ID, "code": code, "status": "completed",
		})
	}
	if order.Status == "in_progress" {
		// 已开工即事实，重复开始不覆盖首次开工时间。
		return appliedOutcome(map[string]any{
			"picking_order_id": order.ID, "code": code, "status": "in_progress",
		})
	}

	startedAt := time.Now()
	if p.StartedAt != "" {
		ts, err := time.Parse(time.RFC3339, p.StartedAt)
		if err != nil {
			return deadOutcome("invalid started_at: " + p.StartedAt)
		}
		startedAt = ts
	}
	// 条件更新兜住并发：期间若被 complete 抢先，这里不能把状态写回去。
	res := tx.Model(&model.PickingOrder{}).
		Where("id = ? AND status = ?", order.ID, "pending").
		Updates(map[string]any{"status": "in_progress", "started_at": startedAt})
	if res.Error != nil {
		return retryableOutcome(res.Error.Error())
	}
	if res.RowsAffected == 0 {
		var after model.PickingOrder
		if err := tx.Select("id", "status").First(&after, order.ID).Error; err != nil {
			return retryableOutcome(err.Error())
		}
		return appliedOutcome(map[string]any{
			"picking_order_id": after.ID, "code": code, "status": after.Status,
		})
	}
	return appliedOutcome(map[string]any{
		"picking_order_id": order.ID, "code": code, "status": "in_progress",
	})
}

// applyPickingOrderComplete 置拣选单完成。已完成即事实，重复完成只回放。
func (s *EdgeOpService) applyPickingOrderComplete(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		Code        string `json:"code"`
		CompletedAt string `json:"completed_at"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	code := strings.TrimSpace(p.Code)
	if code == "" {
		return deadOutcome("code required")
	}

	var order model.PickingOrder
	if err := tx.Where("code = ?", code).First(&order).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return retryableOutcome("picking order not found: " + code)
		}
		return retryableOutcome(err.Error())
	}
	if order.Status == "completed" {
		return appliedOutcome(map[string]any{
			"picking_order_id": order.ID, "code": code, "status": "completed",
		})
	}

	completedAt := time.Now()
	if p.CompletedAt != "" {
		ts, err := time.Parse(time.RFC3339, p.CompletedAt)
		if err != nil {
			return deadOutcome("invalid completed_at: " + p.CompletedAt)
		}
		completedAt = ts
	}
	if err := tx.Model(&model.PickingOrder{}).Where("id = ?", order.ID).
		Updates(map[string]any{"status": "completed", "completed_at": completedAt}).Error; err != nil {
		return retryableOutcome(err.Error())
	}
	return appliedOutcome(map[string]any{
		"picking_order_id": order.ID, "code": code, "status": "completed",
	})
}

// applyPalletComplete 落一垛来自边端手工补录的栈板。
//
// 与 PLC 出垛走同一个落垛函数（processPackingCompleteTx），
// 只是入口不同：PLC 走事件通道，手工走 op 通道。
// 归属包装单用**业务编码**而不是边端自增 id——两端 id 不同域，
// 直接拿边端 id 只会把栈板挂到中心别的单上，而且无法发现。
func (s *EdgeOpService) applyPalletComplete(tx *gorm.DB, in OpsInput) applyOutcome {
	var p struct {
		PalletCode  string  `json:"pallet_code"`
		LotCode     string  `json:"lot_code"`
		GradeCode   string  `json:"grade_code"`
		BobbinCount int     `json:"bobbin_count"`
		Layers      int     `json:"layers"`
		TotalWeight float64 `json:"total_weight"`
		OrderCode   string  `json:"packing_order_code"`
		Palletizer  int64   `json:"palletizer_id"`
		ProductDate string  `json:"product_date"`
		DailyID     int     `json:"daily_id"`
		// BobbinCodes 是本垛丝饼的业务编码。跨端只认 code：
		// 两边自增 id 不同域，收 id 会把垛关联到别的锭上。
		BobbinCodes []string `json:"bobbin_codes"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return deadOutcome("invalid payload: " + err.Error())
	}
	palletCode := strings.TrimSpace(p.PalletCode)
	lotCode := strings.TrimSpace(p.LotCode)
	if palletCode == "" || lotCode == "" || p.BobbinCount < 1 {
		return deadOutcome("pallet_code/lot_code/bobbin_count required")
	}

	var lot model.Lot
	if err := tx.Where("code = ?", lotCode).First(&lot).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 批次没到中心就落垛会把 trace 断在这里，等主数据同步后重试。
			return retryableOutcome("lot not found: " + lotCode)
		}
		return retryableOutcome(err.Error())
	}

	req := PackingCompleteRequest{
		PalletCode:  palletCode,
		LotID:       lot.ID,
		GradeCode:   p.GradeCode,
		BobbinCount: p.BobbinCount,
		Layers:      p.Layers,
		TotalWeight: p.TotalWeight,
	}

	// 把边端上行的业务编码解析成本地丝饼 id，交给共用的落垛函数
	// 写 pallet_bobbins 并更新丝饼状态（不在这里重复实现一遍）。
	// 解析不到的 code 只告警：一个脏编码不该让整垛实物记录丢失。
	codes := make([]string, 0, len(p.BobbinCodes))
	seen := make(map[string]struct{}, len(p.BobbinCodes))
	for _, c := range p.BobbinCodes {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		codes = append(codes, c)
	}
	if len(codes) > 0 {
		var ids []int64
		if err := tx.Model(&model.Bobbin{}).
			Where("lot_id = ? AND code IN ?", lot.ID, codes).
			Pluck("id", &ids).Error; err != nil {
			return retryableOutcome(err.Error())
		}
		if len(ids) < len(codes) {
			logger.L.Warnw("pallet complete: 部分丝饼编码在中心不存在，只关联解析到的",
				"pallet_code", palletCode, "lot_code", lotCode,
				"incoming", len(codes), "resolved", len(ids))
		}
		// 已经挂在某块栈板上的锭不能再关联一次：同一锭出现在两块栈板上
		// 会让追溯与库存同时出错。边端正常情况下会先本地置位，
		// 这里是中心侧的防线（断网重装/旧版本边端都可能送来重复 code）。
		unlinked, err := excludeAttachedBobbins(tx, ids, palletCode)
		if err != nil {
			return retryableOutcome(err.Error())
		}
		req.BobbinIDs = unlinked
	}
	if p.Palletizer > 0 {
		req.PalletizerID = &p.Palletizer
	}
	if p.DailyID > 0 {
		req.DailyID = &p.DailyID
	}
	if p.ProductDate != "" {
		for _, layout := range []string{"2006-01-02", time.RFC3339} {
			if t, err := time.Parse(layout, p.ProductDate); err == nil {
				req.ProductDate = &t
				break
			}
		}
	}
	if code := strings.TrimSpace(p.OrderCode); code != "" {
		var order model.PackingOrder
		if err := tx.Where("code = ?", code).First(&order).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return retryableOutcome(err.Error())
			}
			// 订单建单 op 与落垛 op 走同一条 outbox，且建单在前；
			// 查不到只可能是建单还没送达（或建单已 dead）。这里返回
			// retryable 让落垛等建单，而不是按无归属落库——一旦 applied，
			// 同 op_key 重放只回放结果，这垛就永久失去归属，没有补挂通道。
			return retryableOutcome("packing order not found: " + code)
		}
		id := order.ID
		req.PackingOrderID = &id
	}

	pallet, err := processPackingCompleteTx(tx, req)
	if err != nil {
		return retryableOutcome(err.Error())
	}
	return appliedOutcome(map[string]any{
		"pallet_code": pallet.Code, "pallet_id": pallet.ID,
		"packing_order_id": pallet.PackingOrderID,
	})
}
