package service

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/packingcode"
	"github.com/igh-platform/igh-platform/internal/shared/pickingcode"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type OrderService struct {
	db *gorm.DB
}

func NewOrderService(db *gorm.DB) *OrderService {
	return &OrderService{db: db}
}

// --- Picking Orders ---

func (s *OrderService) ListPickingOrders(lotID int64, status string, page, pageSize int) ([]model.PickingOrder, int64, error) {
	var orders []model.PickingOrder
	var total int64
	q := s.db.Model(&model.PickingOrder{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&orders).Error
	return orders, total, err
}

// ErrPickingCodeExists 表示拣选单业务编码已被占用（HTTP 层映射为 409）。
var ErrPickingCodeExists = errors.New("拣选单编码已存在")

// CreatePickingOrder 建单并补齐业务编码。
//
// 与包装单同一套规则：中心补码固定来源段 center，边端编码原样保留。
// 没有编码时开工/完成的事实就无法跨端对上号，所以建单必须落码。
func (s *OrderService) CreatePickingOrder(order *model.PickingOrder) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		code := ""
		if order.Code != nil {
			code = strings.TrimSpace(*order.Code)
		}
		if code == "" {
			gen, err := pickingcode.Next(tx, pickingcode.CenterSource, time.Now())
			if err != nil {
				return err
			}
			code = gen
		} else {
			var n int64
			if err := tx.Model(&model.PickingOrder{}).Where("code = ?", code).Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				return ErrPickingCodeExists
			}
		}
		order.Code = &code
		if err := tx.Create(order).Error; err != nil {
			// 并发下的最终裁决仍是唯一索引。
			if isDuplicateKey(err) {
				return ErrPickingCodeExists
			}
			return err
		}
		return nil
	})
}

func (s *OrderService) StartPickingOrder(id int64) error {
	now := time.Now()
	res := s.db.Model(&model.PickingOrder{}).Where("id = ? AND status = ?", id, "pending").
		Updates(map[string]any{"status": "in_progress", "started_at": now})
	return checkOrderTransition(res)
}

func (s *OrderService) CompletePickingOrder(id int64) error {
	now := time.Now()
	res := s.db.Model(&model.PickingOrder{}).Where("id = ? AND status = ?", id, "in_progress").
		Updates(map[string]any{"status": "completed", "completed_at": now})
	return checkOrderTransition(res)
}

// ErrOrderStateConflict 表示目标订单不存在，或当前状态不允许本次转移。
//
// RowsAffected==0 意味着 Update 没有命中任何行；旧实现只看 Updates().Error，
// 会把这种情况当成成功返回 200。重复点击或页面数据陈旧时，
// 操作工看到"成功"却没有任何写入，状态实际没有流转。
var ErrOrderStateConflict = errors.New("order state conflict")

// checkOrderTransition 把 GORM 的更新结果翻译成业务错误。
func checkOrderTransition(res *gorm.DB) error {
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrOrderStateConflict
	}
	return nil
}

// --- Packing Orders ---

func (s *OrderService) ListPackingOrders(lotID int64, status string, page, pageSize int) ([]model.PackingOrder, int64, error) {
	var orders []model.PackingOrder
	var total int64
	q := s.db.Model(&model.PackingOrder{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&orders).Error
	return orders, total, err
}

// ErrPackingCodeExists 表示包装单业务编码已被占用（HTTP 层映射为 409）。
var ErrPackingCodeExists = errors.New("包装单编码已存在")

// CreatePackingOrder 建单并补齐业务编码。
//
// 中心补码与边端同一套生成器，只是来源段固定为 center：
// 两端编码格式不一致时，同一个业务单在两端会被当成两张。
// 调用方未给编码时生成；给了就校验占用，重复直接报冲突而不是静默改写。
func (s *OrderService) CreatePackingOrder(order *model.PackingOrder) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		code := ""
		if order.Code != nil {
			code = strings.TrimSpace(*order.Code)
		}
		if code == "" {
			gen, err := packingcode.Next(tx, packingcode.CenterSource, time.Now())
			if err != nil {
				return err
			}
			code = gen
		} else {
			var n int64
			if err := tx.Model(&model.PackingOrder{}).Where("code = ?", code).Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				return ErrPackingCodeExists
			}
		}
		order.Code = &code
		if err := tx.Create(order).Error; err != nil {
			// 并发下的最终裁决仍是唯一索引。
			if isDuplicateKey(err) {
				return ErrPackingCodeExists
			}
			return err
		}
		return nil
	})
}

func (s *OrderService) StartPackingOrder(id int64) error {
	now := time.Now()
	res := s.db.Model(&model.PackingOrder{}).Where("id = ? AND status = ?", id, "pending").
		Updates(map[string]any{"status": "in_progress", "started_at": now})
	return checkOrderTransition(res)
}

// CompletePackingOrder 人工完成一张包装单。
//
// 只允许 in_progress→completed：pending 直接完成说明现场漏了开工，
// 按状态冲突返回比静默补一步更符合"每一步都是现场事实"的语义。
// 与拣选单共用 ErrOrderStateConflict，HTTP 层据此统一映射 409。
func (s *OrderService) CompletePackingOrder(id int64) error {
	now := time.Now()
	res := s.db.Model(&model.PackingOrder{}).Where("id = ? AND status = ?", id, "in_progress").
		Updates(map[string]any{"status": "completed", "completed_at": now})
	return checkOrderTransition(res)
}

// --- Pallets ---

func (s *OrderService) ListPallets(lotID int64, status string, page, pageSize int) ([]model.Pallet, int64, error) {
	var pallets []model.Pallet
	var total int64
	q := s.db.Model(&model.Pallet{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&pallets).Error
	return pallets, total, err
}

// PackingCompleteRequest 是一次"堆垛完成"的完整输入。
//
// 用结构体而不是长参数表：字段还要继续加（打包机号、生产日期、锭列表），
// 位置参数每加一个都要改所有调用点，且同类参数（int, int）极易传错顺序。
type PackingCompleteRequest struct {
	// PalletCode 是栈板编码，同时用作幂等键（表上有唯一索引）
	PalletCode string
	LotID      int64
	GradeCode  string
	// BobbinCount 是这垛的锭数，用于进度累加
	BobbinCount int
	Layers      int
	TotalWeight float64
	// PackingOrderID 为空表示这垛不归属任何包装单（手工堆垛/补录）
	PackingOrderID *int64
	// BobbinIDs 是实际上了这垛的丝饼 id。为空时只记录锭数、不建关联，
	// 不能凭空猜：猜错会导致追溯查到别的锭。
	BobbinIDs []int64
	// PalletizerID / ProductDate / DailyID 用于补齐栈板主数据，可为空
	PalletizerID *int64
	ProductDate  *time.Time
	DailyID      *int
}

// ProcessPackingComplete 落一垛。
//
// 幂等语义：以 PalletCode 为键，边端至少一次投递重传同一垛时直接返回已有记录，
// 不重复创建、也不重复累加包装单进度。
//
// 旧实现有三个缺陷（已修）：
//  1. packed_quantity 先 +bobbinCount，随后又用 order.PackedQuantity+bobbinCount
//     判完成 —— 第二次读取到的已是累加后的值，等于加了两次，包装单会提前完成
//  2. 没有幂等：重传撞 code 唯一索引，整条事务回滚，事件被当成失败处理
//  3. 不写 pallet_bobbins：只留一个数字，事后无法追溯是哪几锭
func (s *OrderService) ProcessPackingComplete(req PackingCompleteRequest) (*model.Pallet, error) {
	var pallet *model.Pallet
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		pallet, err = processPackingCompleteTx(tx, req)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("process packing: %w", err)
	}
	return pallet, nil
}

// processPackingCompleteTx 在调用方事务内落一垛。
//
// 与 PLC 事件通道共用同一份实现：手工补录/边端上行与 PLC 出垛
// 必须走完全相同的幂等、进度累加与追溯关联逻辑，
// 否则同一种实物事实会因入口不同而算出不同结果。
func processPackingCompleteTx(tx *gorm.DB, req PackingCompleteRequest) (*model.Pallet, error) {
	if req.PalletCode == "" {
		return nil, fmt.Errorf("栈板编码为空")
	}

	// 幂等：已存在就不重复建行。但"先落垛、后建单"的垛当时是无归属的，
	// 这里补挂一次：只有在本地归属为空且本次带了有效归属时才回填，
	// 避免重放覆盖已有归属或重复累加进度。
	var existing model.Pallet
	if err := tx.Where("code = ?", req.PalletCode).First(&existing).Error; err == nil {
		if req.PackingOrderID != nil && existing.PackingOrderID == nil {
			var n int64
			if err := tx.Model(&model.PackingOrder{}).Where("id = ?", *req.PackingOrderID).Count(&n).Error; err != nil {
				return nil, err
			}
			if n > 0 {
				res := tx.Model(&model.Pallet{}).
					Where("id = ? AND packing_order_id IS NULL", existing.ID).
					Update("packing_order_id", *req.PackingOrderID)
				if res.Error != nil {
					return nil, res.Error
				}
				// 只有本次真正抢到回填的才累加进度：并发下另一个事务可能
				// 已经挂好归属，RowsAffected=0 时再累加会把进度算两遍。
				if res.RowsAffected == 1 {
					existing.PackingOrderID = req.PackingOrderID
					if err := completeProgress(tx, *req.PackingOrderID, existing.BobbinCount); err != nil {
						return nil, err
					}
					logger.L.Infow("packing complete: 无归属垛已补挂包装单",
						"pallet_code", existing.Code, "packing_order_id", *req.PackingOrderID)
				}
			}
		} else if req.PackingOrderID != nil && existing.PackingOrderID != nil &&
			*req.PackingOrderID != *existing.PackingOrderID {
			logger.L.Warnw("packing complete: 垛已有归属，忽略本次不同归属",
				"pallet_code", existing.Code,
				"existing_order_id", *existing.PackingOrderID,
				"incoming_order_id", *req.PackingOrderID)
		}
		return &existing, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	weight := req.TotalWeight

	// 包装单是可选归属字段，不能让一个坏 id 吞掉整垛实物记录：
	// completeProgress 查不到单会返回错误，事务随即回滚，
	// 刚插入的 pallet / pallet_bobbins / 丝饼状态一起消失，
	// 而边端事件已确认、无法重放。这里先确认归属存在，
	// 不存在就按"无归属"落垛并告警，不改动任何已有包装单进度。
	packingOrderID := req.PackingOrderID
	if packingOrderID != nil {
		var n int64
		if err := tx.Model(&model.PackingOrder{}).Where("id = ?", *packingOrderID).Count(&n).Error; err != nil {
			return nil, err
		}
		if n == 0 {
			logger.L.Warnw("packing complete: 包装单不存在，按无归属落垛",
				"pallet_code", req.PalletCode, "packing_order_id", *packingOrderID)
			packingOrderID = nil
		}
	}

	pallet := &model.Pallet{
		Code:           req.PalletCode,
		LotID:          req.LotID,
		GradeCode:      req.GradeCode,
		Layers:         req.Layers,
		BobbinCount:    req.BobbinCount,
		PackingOrderID: packingOrderID,
		PalletizerID:   req.PalletizerID,
		ProductDate:    req.ProductDate,
		DailyID:        req.DailyID,
		Status:         "created",
	}
	// 0 权重视为"未上报"，存 NULL 而不是 0.000，
	// 否则报表里会把它当成真实重量参与平均。
	if req.TotalWeight != 0 {
		pallet.TotalWeight = &weight
	}
	if err := tx.Create(pallet).Error; err != nil {
		return nil, err
	}

	// 建立栈板-丝饼关联，并把丝饼置为"已包装"。
	// 用 OnConflict DoNothing：同一锭重复上报不该让整垛失败。
	// 插入前再过滤一次已挂垛的锭：本函数同时服务 PLC 事件与手工两条入口，
	// 不能依赖每个调用方都先做过排除（同一锭挂两块栈板会污染追溯）。
	bobbinIDs, err := excludeAttachedBobbins(tx, req.BobbinIDs, req.PalletCode)
	if err != nil {
		return nil, err
	}
	if len(bobbinIDs) > 0 {
		now := time.Now()
		links := make([]model.PalletBobbin, 0, len(bobbinIDs))
		for _, id := range bobbinIDs {
			if id <= 0 {
				continue
			}
			links = append(links, model.PalletBobbin{
				PalletID:  pallet.ID,
				BobbinID:  id,
				CreatedAt: now,
			})
		}
		if len(links) > 0 {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
				Create(&links).Error; err != nil {
				return nil, err
			}
			if err := tx.Model(&model.Bobbin{}).
				Where("id IN ?", bobbinIDs).
				Updates(map[string]any{
					"status":           "packed",
					"current_position": "pallet",
					"updated_at":       now,
				}).Error; err != nil {
				return nil, err
			}
		}
	}

	if packingOrderID != nil {
		if err := completeProgress(tx, *packingOrderID, req.BobbinCount); err != nil {
			return nil, err
		}
	}
	return pallet, nil
}

// excludeAttachedBobbins 过滤掉已经挂在任意栈板上的丝饼 id。
//
// 同一锭只能属于一块栈板：重复关联会让追溯同时命中两块垛、库存也算两遍。
// 边端应当在新垛落库时就把锭置为已上垛；这里是中心侧的幂等防线，
// 覆盖断网重装、旧版本边端、手工重复补录等情况。
func excludeAttachedBobbins(tx *gorm.DB, ids []int64, palletCode string) ([]int64, error) {
	if len(ids) == 0 {
		return ids, nil
	}
	var attached []int64
	if err := tx.Model(&model.PalletBobbin{}).
		Where("bobbin_id IN ?", ids).
		Pluck("bobbin_id", &attached).Error; err != nil {
		return nil, err
	}
	if len(attached) == 0 {
		return ids, nil
	}
	taken := make(map[int64]struct{}, len(attached))
	for _, id := range attached {
		taken[id] = struct{}{}
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := taken[id]; ok {
			continue
		}
		out = append(out, id)
	}
	logger.L.Warnw("packing complete: 排除已挂垛的丝饼，避免同一锭挂到两块栈板",
		"pallet_code", palletCode, "excluded", len(ids)-len(out))
	return out, nil
}

// completeProgress 累加包装单进度并在达到目标时结束它。
//
// 判完成必须用**累加后回读**的值，不能拿累加前的快照再加一次。
func completeProgress(tx *gorm.DB, orderID int64, delta int) error {
	if err := tx.Model(&model.PackingOrder{}).Where("id = ?", orderID).
		Update("packed_quantity", gorm.Expr("packed_quantity + ?", delta)).Error; err != nil {
		return err
	}

	var order model.PackingOrder
	if err := tx.First(&order, orderID).Error; err != nil {
		return err
	}
	if order.Status == "completed" {
		return nil
	}
	if order.PackedQuantity >= order.TargetQuantity {
		now := time.Now()
		return tx.Model(&model.PackingOrder{}).Where("id = ?", orderID).
			Updates(map[string]any{"status": "completed", "completed_at": now}).Error
	}
	return nil
}
