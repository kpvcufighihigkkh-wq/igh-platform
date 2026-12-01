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

	// trolleys 只允许新建：按 number/rfid 判重，已存在即状态冲突。
	//
	// 列名必须是 rf_id（GORM 把字段 RFID 转成 rf_id）。这里曾写成 "rfid"，
	// SQLite 上语句报错但不中止后续、错误又被忽略，判重静默失效；
	// PostgreSQL 上语句报错即整事务中止，表现为永久 retryable。
	// 因此每个查询都必须检查错误，不能靠"计数为 0"推断不存在。
	var cnt int64
	if p.RFID != "" {
		if err := tx.Model(&model.Trolley{}).Where("rf_id = ?", p.RFID).Count(&cnt).Error; err != nil {
			return retryableOutcome(err.Error())
		}
	}
	if cnt == 0 {
		if err := tx.Model(&model.Trolley{}).Where("number = ?", p.Number).Count(&cnt).Error; err != nil {
			return retryableOutcome(err.Error())
		}
	}
	if cnt > 0 {
		return conflictOutcome(fmt.Sprintf("trolley already exists (number=%d rfid=%s)", p.Number, p.RFID))
	}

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
