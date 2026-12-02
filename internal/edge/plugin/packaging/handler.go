package packaging

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"github.com/igh-platform/igh-platform/internal/shared/packingcode"
	"github.com/igh-platform/igh-platform/internal/shared/pickingcode"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
)

type handler struct {
	db *gorm.DB
	// edgeID 用于生成包装单编码与 outbox 的 op_key；为空时建单直接报错。
	edgeID string
}

func (h *handler) listPickingOrders(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}

	var total int64
	q := h.db.Model(&model.PickingOrder{})
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}
	if status := c.Query("status"); status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)

	var orders []model.PickingOrder
	q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&orders)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"total": total, "items": orders}})
}

// createPickingOrderReq 是拣选单建单的显式入参。
//
// 不直接绑定 model.PickingOrder：id/status/started_at 是两端各自的派生列，
// 让客户端传等于把内部结构暴露成协议。
type createPickingOrderReq struct {
	LotID       int64  `json:"lot_id" binding:"required"`
	WarehouseID int64  `json:"warehouse_id"`
	GradeCode   string `json:"grade_code"`
	Quantity    int    `json:"quantity" binding:"required,min=1"`
	// Code 可选：外部系统已给定单号时沿用；为空时边端本地生成。
	Code string `json:"code"`
}

var (
	errPickingCodeExists = errors.New("拣选单编码已存在")
	errPickingNoCode     = errors.New("拣选单缺少业务编码")
	errPickingState      = errors.New("拣选单当前状态不允许该操作")
)

// createPickingOrder 在边端建单。
//
// 本地写库、生成/校验编码、outbox 入队同事务：现场看到"单已建"与
// 中心能收到这张单必须是同一个事实，任何一半成功都会造成长期不一致。
func (h *handler) createPickingOrder(c *gin.Context) {
	var req createPickingOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}

	code := strings.TrimSpace(req.Code)
	now := time.Now()
	var order model.PickingOrder
	err := h.db.Transaction(func(tx *gorm.DB) error {
		// 批次/仓库必须已同步到本地：编一个中心解析不到的编码只会变成永久 retryable。
		var lot model.Lot
		if err := tx.Select("id", "code").First(&lot, req.LotID).Error; err != nil {
			return err
		}
		var warehouseCode string
		if req.WarehouseID > 0 {
			var wh model.Warehouse
			if err := tx.Select("id", "code").First(&wh, req.WarehouseID).Error; err != nil {
				return err
			}
			warehouseCode = wh.Code
		}

		if code == "" {
			gen, err := pickingcode.Next(tx, h.edgeID, now)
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
				return errPickingCodeExists
			}
		}

		order = model.PickingOrder{
			Code:        &code,
			LotID:       lot.ID,
			WarehouseID: req.WarehouseID,
			GradeCode:   req.GradeCode,
			Quantity:    req.Quantity,
			Status:      "pending",
			CreatedAt:   now,
		}
		if err := tx.Create(&order).Error; err != nil {
			// 并发下预查可能都通过，最终仍由唯一索引裁决。
			if isDuplicateKey(err) {
				return errPickingCodeExists
			}
			return err
		}

		return outbox.Enqueue(tx, h.edgeID, outbox.EventPickingOrderCreate, code, 0, map[string]any{
			"code":           code,
			"lot_code":       lot.Code,
			"warehouse_code": warehouseCode,
			"grade_code":     req.GradeCode,
			"quantity":       req.Quantity,
			"created_at":     now.Format(time.RFC3339),
			"status":         "pending",
		})
	})
	if err != nil {
		switch {
		case errors.Is(err, errPickingCodeExists):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "批次或仓库不存在"})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusCreated, types.Response{Code: 0, Data: order})
}

// startPickingOrder 开工一张拣选单。
//
// 本地状态更新与 start 上行同事务：现场看到"已开工"而中心停在 pending，
// 两端对在制单的判断就会长期分叉。条件更新保证重复点击只成功一次，
// 命中 0 行按 409 返回，不产生第二条 op。
func (h *handler) startPickingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if id <= 0 {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "非法订单 id"})
		return
	}

	now := time.Now()
	var code string
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var order model.PickingOrder
		if err := tx.First(&order, id).Error; err != nil {
			return err
		}
		if order.Code == nil || strings.TrimSpace(*order.Code) == "" {
			// 存量单没有编码就无法生成跨端业务键，不能发一条空 code 的操作。
			return errPickingNoCode
		}
		code = strings.TrimSpace(*order.Code)

		result := tx.Model(&model.PickingOrder{}).
			Where("id = ? AND status = ?", id, "pending").
			Updates(map[string]any{"status": "in_progress", "started_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			// 已完成/已开工/被另一端改过：与完成同一口径返回 409，且不再入队。
			return errPickingState
		}

		return outbox.Enqueue(tx, h.edgeID, outbox.EventPickingOrderStart, code, 2, map[string]any{
			"code":       code,
			"started_at": now.Format(time.RFC3339),
			"status":     "in_progress",
		})
	})
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "订单不存在"})
		case errors.Is(err, errPickingNoCode), errors.Is(err, errPickingState):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0})
}

// completePickingOrder 完成一张拣选单。
//
// 只允许 in_progress→completed：pending 直接完成说明现场漏了开工，
// 按状态冲突返回比静默补一步更符合"每一步都是现场事实"的语义。
func (h *handler) completePickingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if id <= 0 {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "非法订单 id"})
		return
	}

	now := time.Now()
	var code string
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var order model.PickingOrder
		if err := tx.First(&order, id).Error; err != nil {
			return err
		}
		if order.Code == nil || strings.TrimSpace(*order.Code) == "" {
			return errPickingNoCode
		}
		code = strings.TrimSpace(*order.Code)

		result := tx.Model(&model.PickingOrder{}).
			Where("id = ? AND status = ?", id, "in_progress").
			Updates(map[string]any{"status": "completed", "completed_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errPickingState
		}

		return outbox.Enqueue(tx, h.edgeID, outbox.EventPickingOrderComplete, code, 1, map[string]any{
			"code":         code,
			"completed_at": now.Format(time.RFC3339),
			"status":       "completed",
		})
	})
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "订单不存在"})
		case errors.Is(err, errPickingNoCode), errors.Is(err, errPickingState):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0})
}

func (h *handler) listPackingOrders(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}

	var total int64
	q := h.db.Model(&model.PackingOrder{})
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}
	if status := c.Query("status"); status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)

	var orders []model.PackingOrder
	q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&orders)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"total": total, "items": orders}})
}

// createPackingOrderReq 是建单的显式入参。
//
// 不再直接绑定 model.PackingOrder：那张表里有 id、packed_quantity、
// status 等中心/边端各自的派生列，让客户端传等于把内部结构暴露成协议。
type createPackingOrderReq struct {
	LotID          int64  `json:"lot_id" binding:"required"`
	GradeCode      string `json:"grade_code"`
	TargetQuantity int    `json:"target_quantity" binding:"required,min=1"`
	// PalletizerID 可选：包装工位页当前不采集，缺省 0 表示未指定打包机。
	PalletizerID int64 `json:"palletizer_id"`
	// Code 可选：外部系统已给定单号时沿用；为空时边端本地生成。
	Code string `json:"code"`
}

var (
	errPackingCodeExists = errors.New("包装单编码已存在")
	errPackingCompleted  = errors.New("包装单已完成")
	errPackingNoCode     = errors.New("包装单缺少业务编码")
	errPackingBadState   = errors.New("包装单当前状态不允许完成")
	errPackingNotPending = errors.New("包装单当前状态不允许开始")
)

// createPackingOrder 在边端建单。
//
// 本地写库、生成/校验编码、outbox 入队必须同事务：
// 现场看到"单已建"与中心能收到这张单是同一个事实，
// 任何一半成功都会造成两端长期不一致，而且没有对账通道能自动补上。
func (h *handler) createPackingOrder(c *gin.Context) {
	var req createPackingOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}

	code := strings.TrimSpace(req.Code)
	now := time.Now()
	var order model.PackingOrder
	err := h.db.Transaction(func(tx *gorm.DB) error {
		// 批次必须已同步到本地：编一个中心解析不到的 lot_code 只会变成永久 retryable。
		var lot model.Lot
		if err := tx.Select("id", "code").First(&lot, req.LotID).Error; err != nil {
			return err
		}

		if code == "" {
			gen, err := packingcode.Next(tx, h.edgeID, now)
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
				return errPackingCodeExists
			}
		}

		order = model.PackingOrder{
			Code:           &code,
			LotID:          lot.ID,
			GradeCode:      req.GradeCode,
			PalletizerID:   req.PalletizerID,
			TargetQuantity: req.TargetQuantity,
			PackedQuantity: 0,
			Status:         "pending",
			CreatedAt:      now,
		}
		if err := tx.Create(&order).Error; err != nil {
			// 并发下预查可能都通过，最终仍由唯一索引裁决。
			if isDuplicateKey(err) {
				return errPackingCodeExists
			}
			return err
		}

		return outbox.Enqueue(tx, h.edgeID, outbox.EventPackingOrderCreate, code, 0, map[string]any{
			"code":            code,
			"lot_code":        lot.Code,
			"grade_code":      req.GradeCode,
			"palletizer_id":   req.PalletizerID,
			"target_quantity": req.TargetQuantity,
			"created_at":      now.Format(time.RFC3339),
			"status":          "pending",
		})
	})
	if err != nil {
		switch {
		case errors.Is(err, errPackingCodeExists):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "批次不存在"})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusCreated, types.Response{Code: 0, Data: order})
}

// completePackingOrder 人工结束一张包装单。
//
// 只有 pending/in_progress 可完成；已完成再次调用返回 409，
// 避免重复点击在 outbox 里堆出第二条 complete。
func (h *handler) completePackingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if id <= 0 {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "非法订单 id"})
		return
	}

	now := time.Now()
	var code string
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var order model.PackingOrder
		if err := tx.First(&order, id).Error; err != nil {
			return err
		}
		if order.Code == nil || strings.TrimSpace(*order.Code) == "" {
			// 存量单没有编码就无法生成跨端业务键，不能发一条空 code 的操作。
			return errPackingNoCode
		}
		code = strings.TrimSpace(*order.Code)
		if order.Status == "completed" {
			return errPackingCompleted
		}
		if order.Status != "pending" && order.Status != "in_progress" {
			return errPackingBadState
		}

		result := tx.Model(&model.PackingOrder{}).
			Where("id = ? AND status IN ?", id, []string{"pending", "in_progress"}).
			Updates(map[string]any{"status": "completed", "completed_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			// 并发下已被另一端完成：保持 409，不重复入队。
			return errPackingCompleted
		}

		return outbox.Enqueue(tx, h.edgeID, outbox.EventPackingOrderComplete, code, 1, map[string]any{
			"code":         code,
			"completed_at": now.Format(time.RFC3339),
			"status":       "completed",
			// 边端本地累计的完成数随完成事实一起上行：
			// 中心可能因旧通道漏累加而停在 0，人工结束时以边端最终值为准。
			"packed_quantity": order.PackedQuantity,
		})
	})
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "订单不存在"})
		case errors.Is(err, errPackingCompleted),
			errors.Is(err, errPackingNoCode),
			errors.Is(err, errPackingBadState):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"id": id, "code": code, "status": "completed"}})
}

// isDuplicateKey 识别唯一键冲突，兼容 PostgreSQL 与 SQLite 的报错文本。
// 只为把"重复单号"映射成 409，不引入数据库驱动特定的错误类型。
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate") ||
		strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "sqlstate 23505") ||
		strings.Contains(msg, "already exists")
}

// startPackingOrder 开工一张包装单。
//
// 本地 pending→in_progress 与 start 上行必须同事务：
// 现场看到"已开工"而中心永远停在 pending，两端对"在制单"的判断就会长期分叉，
// 而且没有对账通道能自动补上。条件更新保证重复点击只成功一次；
// 命中 0 行按 409 返回（与 complete 一致），不产生第二条 op。
func (h *handler) startPackingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if id <= 0 {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "非法订单 id"})
		return
	}

	now := time.Now()
	var code string
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var order model.PackingOrder
		if err := tx.First(&order, id).Error; err != nil {
			return err
		}
		if order.Code == nil || strings.TrimSpace(*order.Code) == "" {
			// 存量单没有编码就无法生成跨端业务键，不能发一条空 code 的操作。
			return errPackingNoCode
		}
		code = strings.TrimSpace(*order.Code)

		result := tx.Model(&model.PackingOrder{}).
			Where("id = ? AND status = ?", id, "pending").
			Updates(map[string]any{"status": "in_progress", "started_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			// 已完成/已开工/被另一端改过：与 complete 同一口径返回 409，
			// 且不再入队——重传一条 start 对中心没有新事实。
			return errPackingNotPending
		}

		return outbox.Enqueue(tx, h.edgeID, outbox.EventPackingOrderStart, code, 2, map[string]any{
			"code":       code,
			"started_at": now.Format(time.RFC3339),
			"status":     "in_progress",
		})
	})
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "订单不存在"})
		case errors.Is(err, errPackingNoCode),
			errors.Is(err, errPackingNotPending):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"id": id, "code": code, "status": "in_progress"}})
}

func (h *handler) listPallets(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}

	var total int64
	q := h.db.Model(&model.Pallet{})
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}
	if status := c.Query("status"); status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)

	var pallets []model.Pallet
	q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&pallets)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"total": total, "items": pallets}})
}

type completePackingReq struct {
	PalletCode     string  `json:"pallet_code" binding:"required"`
	LotID          int64   `json:"lot_id" binding:"required"`
	GradeCode      string  `json:"grade_code" binding:"required"`
	BobbinCount    int     `json:"bobbin_count" binding:"required,min=1"`
	Layers         int     `json:"layers" binding:"required,min=1"`
	TotalWeight    float64 `json:"total_weight"`
	PackingOrderID *int64  `json:"packing_order_id"`
}

// completePacking 在边端落一垛。
//
// 与中心 OrderService.ProcessPackingComplete 保持同一套语义，
// 否则断网期间边端记的进度和联网后中心记的对不上：
//   - 幂等：同一个 code 重复提交直接返回已有记录
//   - 进度按**锭数**累加（旧实现按垛 +1，与中心不一致）
//   - 判完成用累加后回读的值，不能拿累加前的快照再加一次
func (h *handler) completePacking(c *gin.Context) {
	var req completePackingReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}

	var pallet model.Pallet
	err := h.db.Transaction(func(tx *gorm.DB) error {
		// 批次编码是跨端业务键：中心只按它认批次，不收边端自增 id。
		var lot model.Lot
		if err := tx.Select("id", "code").First(&lot, req.LotID).Error; err != nil {
			return err
		}

		// 归属包装单同样只发编码。包装单可以是边端新建的，
		// 其自增 id 与中心不同域，直接发 id 会把垛挂到中心别的单上。
		orderCode := ""
		if req.PackingOrderID != nil && *req.PackingOrderID > 0 {
			var order model.PackingOrder
			if err := tx.Select("id", "code").First(&order, *req.PackingOrderID).Error; err != nil {
				return err
			}
			if order.Code != nil {
				orderCode = strings.TrimSpace(*order.Code)
			}
		}

		var existing model.Pallet
		if err := tx.Where("code = ?", req.PalletCode).First(&existing).Error; err == nil {
			pallet = existing
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		} else {
			weight := &req.TotalWeight
			if req.TotalWeight == 0 {
				weight = nil
			}
			pallet = model.Pallet{
				Code:           req.PalletCode,
				LotID:          req.LotID,
				GradeCode:      req.GradeCode,
				Layers:         req.Layers,
				BobbinCount:    req.BobbinCount,
				TotalWeight:    weight,
				PackingOrderID: req.PackingOrderID,
				Status:         "created",
				CreatedAt:      time.Now(),
			}
			if err := tx.Create(&pallet).Error; err != nil {
				return err
			}

			if req.PackingOrderID != nil {
				if err := tx.Model(&model.PackingOrder{}).Where("id = ?", *req.PackingOrderID).
					Update("packed_quantity",
						gorm.Expr("packed_quantity + ?", req.BobbinCount)).Error; err != nil {
					return err
				}

				var order model.PackingOrder
				if err := tx.First(&order, *req.PackingOrderID).Error; err != nil {
					return err
				}
				if order.Status != "completed" && order.PackedQuantity >= order.TargetQuantity {
					now := time.Now()
					if err := tx.Model(&model.PackingOrder{}).Where("id = ?", order.ID).Updates(map[string]any{
						"status":       "completed",
						"completed_at": now,
					}).Error; err != nil {
						return err
					}
				}
			}
		}

		// 本垛的丝饼明细只上行业务编码：两端的自增 id 不同域，
		// 中心收到 id 只会把垛关联到别的锭上，而且事后无法发现。
		// 取同一批次、当前在包装工位的锭，数量以本次上报的锭数为上限——
		// 上料残留或换批时扫多了，不能全挂到这一垛上。
		// code 为空的存量锭不参与：空串不是有效业务键，中心按 code 解析时
		// 还会误命中别的空码行。
		var bobbinCodes []string
		if err := tx.Model(&model.Bobbin{}).
			Where("lot_id = ? AND current_position = ? AND code <> ?", req.LotID, "packing", "").
			Order("id").Limit(req.BobbinCount).
			Pluck("code", &bobbinCodes).Error; err != nil {
			return err
		}

		payload := map[string]any{
			"pallet_code":        req.PalletCode,
			"lot_code":           lot.Code,
			"grade_code":         req.GradeCode,
			"bobbin_count":       req.BobbinCount,
			"layers":             req.Layers,
			"total_weight":       req.TotalWeight,
			"packing_order_code": orderCode,
		}
		// 取不到明细就不带该字段：中心对"没有明细"的旧语义是只记锭数、
		// 不建关联；发空数组会把两种状态混在一起。
		if len(bobbinCodes) > 0 {
			payload["bobbin_codes"] = bobbinCodes

			// 本垛选中的锭在这里立即置为已上垛，和落垛同一个事务。
			// 不这样做的话，下一垛仍会把同一批锭当成"在包装工位"再次选中，
			// 同一锭会同时出现在两块栈板上。rev+1 是本地事实版本：
			// 防止重启后全量拉取用中心旧值把状态覆盖回 packing。
			if err := tx.Model(&model.Bobbin{}).
				Where("lot_id = ? AND code IN ? AND current_position = ?",
					req.LotID, bobbinCodes, "packing").
				Updates(map[string]any{
					"status":           "packed",
					"current_position": "pallet",
					"updated_at":       time.Now(),
					"rev":              gorm.Expr("rev + 1"),
				}).Error; err != nil {
				return err
			}
		}

		// 本地落库与上行必须同事务：现场看到"这垛记上了"，
		// 中心迟早也要收到；任何一半成功都会让两端长期不一致。
		// 手工补录与 PLC 出垛最终都用同一个落垛函数，这里只负责把事实送出去。
		return outbox.Enqueue(tx, h.edgeID, outbox.EventPalletComplete, req.PalletCode, 0, payload)
	})

	if err != nil {
		// 批次/包装单不存在是调用方可修正的输入问题，不该报 500
		// 让现场以为服务坏了。
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "批次或包装单不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(http.StatusCreated, types.Response{Code: 0, Data: pallet})
}

// intakeReq 是包装工位扫码上料的请求。
//
// 现场动作：操作工把丝饼取下、逐个扫码，扫完一盘后打包机开始堆垛。
// 上料的唯一作用是给这些丝饼打上"在包装工位"的标记——
// 打包机出垛时靠这个标记回查本垛是哪几锭（PalletizerController.bobbinsInPacking）。
type intakeReq struct {
	BobbinIDs []int64 `json:"bobbin_ids" binding:"required,min=1"`
	// PalletizerID 只用于写进 position_detail，便于事后核对是哪台机进的料
	PalletizerID int `json:"palletizer_id"`
	// Replace 为 true 时先清空本工位已有的上料标记再写入。
	// 换批次/换垛时用：否则上一盘的残留会被算进下一垛。
	Replace bool `json:"replace"`
}

// intakeBobbins 把丝饼标记为"在包装工位"。
//
// 为什么必须有这一步：打包机出垛时按 current_position='packing' 回查锭列表，
// 没有这一步就永远查不到，栈板只能记一个锭数、不知道是哪几锭，追溯断链。
//
// 校验逐条给出而不是遇错即停：现场扫码是连续动作，
// 一次把"哪些锭有问题"全列出来才能一次补齐。
func (h *handler) intakeBobbins(c *gin.Context) {
	var req intakeReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}

	var accepted []int64
	var problems []string
	err := h.db.Transaction(func(tx *gorm.DB) error {
		if req.Replace {
			// 清场同样是本地事实变更：递增 rev，避免重启后下行用中心旧值
			// 把刚清掉的 packing 标记又打回来。
			if err := tx.Model(&model.Bobbin{}).
				Where("current_position = ?", "packing").
				Updates(map[string]any{
					"current_position": "warehouse",
					"rev":              gorm.Expr("rev + 1"),
				}).Error; err != nil {
				return err
			}
		}

		for _, id := range req.BobbinIDs {
			if id <= 0 {
				problems = append(problems, fmt.Sprintf("丝饼 id %d 非法", id))
				continue
			}
			var b model.Bobbin
			if err := tx.First(&b, id).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					problems = append(problems, fmt.Sprintf("丝饼 %d 不存在", id))
					continue
				}
				return err
			}
			// 已经上了垛的不该再进料——那会导致同一锭出现在两块栈板上
			if b.CurrentPosition == "pallet" {
				problems = append(problems, fmt.Sprintf("丝饼 %d 已上垛", id))
				continue
			}

			detail := map[string]any{}
			if req.PalletizerID > 0 {
				detail["palletizer"] = req.PalletizerID
			}
			raw, _ := json.Marshal(detail)
			// rev 与 current_position 同一次事实写入：不递增的话，
			// 重启后的全量拉取会用中心旧值覆盖 packing 标记（见 Inbound 的 rev 守卫）。
			if err := tx.Model(&model.Bobbin{}).Where("id = ?", id).Updates(map[string]any{
				"current_position": "packing",
				"position_detail":  string(raw),
				"updated_at":       time.Now(),
				"rev":              gorm.Expr("rev + 1"),
			}).Error; err != nil {
				return err
			}
			accepted = append(accepted, id)
		}
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		return
	}

	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"accepted": accepted,
		"count":    len(accepted),
		"problems": problems,
	}})
}

// getBobbinByCode 按业务编码查丝饼，是扫码上料的第一步。
//
// 扫码枪读出的是标签编码，而 /bobbins/intake 只收自增 id；
// 没有这条查询，现场就没法把"扫到的标签"换成"要上料的锭"，
// 上料入口等于形同虚设，打包机出垛时也回查不到明细。
//
// 只返回页面用得到的最小字段：model.Bobbin 里的 rev、vision_*、position_detail
// 等都是边端内部列，暴露成协议会把内部结构固定下来，后续难以调整。
func (h *handler) getBobbinByCode(c *gin.Context) {
	code := strings.TrimSpace(c.Query("code"))
	if code == "" {
		// 空串不是有效业务键（bobbins.code 的部分唯一索引允许空串），
		// 放行会命中任意一条无码存量行，上料就挂到错误的锭上。
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "缺少丝饼编码"})
		return
	}

	var b model.Bobbin
	err := h.db.Select("id", "code", "lot_id", "current_position", "status", "final_grade", "sorting_grade").
		Where("code = ?", code).First(&b).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 扫错、贴错、别的产线的锭是现场常态：404 让页面能说"查无此丝饼"，
			// 而不是把可修正的输入问题报成系统故障。
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "丝饼不存在"})
			return
		}
		// 不把底层错误回显到页面：SQL 文本会连表名一起带出去，
		// 现场只需要一句系统故障，定位留给服务端日志。
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: "查询丝饼失败"})
		return
	}

	// 页面只展示一个"等级"：优先最终等级；未做最终判级时用分拣等级顶上，
	// 否则刚下线的锭会显示成空白，现场无法核对。
	grade := b.FinalGrade
	if grade == "" {
		grade = b.SortingGrade
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"id":               b.ID,
		"code":             b.Code,
		"lot_id":           b.LotID,
		"current_position": b.CurrentPosition,
		"status":           b.Status,
		"grade":            grade,
	}})
}

// listPackingBobbins 列出当前在包装工位待装的丝饼。
//
// 现场用来核对"扫进来的锭是不是都在"，也是出垛时回查的同一批数据。
func (h *handler) listPackingBobbins(c *gin.Context) {
	var bobbins []model.Bobbin
	q := h.db.Where("current_position = ?", "packing")
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}
	q.Order("id").Find(&bobbins)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"items": bobbins,
		"total": len(bobbins),
	}})
}

func (h *handler) listLots(c *gin.Context) {
	status := c.DefaultQuery("status", "active")
	var lots []model.Lot
	q := h.db.Model(&model.Lot{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Order("id DESC").Limit(100).Find(&lots)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"total": len(lots), "items": lots,
	}})
}

// Suppress unused import warning
var _ = fmt.Sprintf
