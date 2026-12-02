package warehouse

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
)

type handler struct {
	db     *gorm.DB
	edgeID string
}

var (
	errSlotUnavailable = errors.New("slot not available")
	errSlotEmpty       = errors.New("slot is not occupied")
)

// warehouseKey 是仓库操作跨端定位的自然键：仓库编码 + 行列层。
// 边端与中心的 warehouse_slots 自增 id 不同域，不能互传。
func warehouseKey(code string, row, col, layer int) string {
	return code + ":" + strconv.Itoa(row) + "-" + strconv.Itoa(col) + "-" + strconv.Itoa(layer)
}

func (h *handler) listWarehouses(c *gin.Context) {
	var warehouses []model.Warehouse
	h.db.Find(&warehouses)
	// 统一成 {total, items}：前端各工位页面都按 data.items 取值，
	// 返回裸数组会让他们全部拿到空列表，而且不报错——最难查的那种。
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"total": len(warehouses), "items": warehouses,
	}})
}

func (h *handler) getWarehouse(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var wh model.Warehouse
	if err := h.db.First(&wh, id).Error; err != nil {
		c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "warehouse not found"})
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: wh})
}

func (h *handler) getSlots(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	q := h.db.Where("warehouse_id = ?", id)
	if status := c.Query("status"); status != "" {
		q = q.Where("status = ?", status)
	}
	var slots []model.WarehouseSlot
	q.Order("layer_no, row_no, col_no").Find(&slots)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"total": len(slots), "items": slots,
	}})
}

func (h *handler) getStats(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	type statusCount struct {
		Status string `json:"status"`
		Count  int    `json:"count"`
	}
	var results []statusCount
	h.db.Model(&model.WarehouseSlot{}).
		Select("status, count(*) as count").
		Where("warehouse_id = ?", id).
		Group("status").
		Find(&results)

	stats := make(map[string]int)
	for _, r := range results {
		stats[r.Status] = r.Count
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: stats})
}

func (h *handler) allocateSlot(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var slot model.WarehouseSlot
	result := h.db.Where("warehouse_id = ? AND status = ?", id, "empty").
		Order("layer_no, row_no, col_no").
		First(&slot)
	if result.Error != nil {
		c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "no empty slot available"})
		return
	}

	// 预留失败必须报错：返回 200 会让现场以为库位已经占住，
	// 实际没占，下一车可能分到同一个位置。
	//
	// 同时递增 rev：预留是本地事实变更，不递增的话重启后全量拉取
	// 会用中心旧行（empty）整行覆盖，库位被打回空闲。
	if err := h.db.Model(&slot).Updates(map[string]any{
		"status": "reserved", "updated_at": time.Now(),
		"rev": gorm.Expr("rev + 1"),
	}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		return
	}
	slot.Status = "reserved"
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: slot})
}

type inboundReq struct {
	Row          int    `json:"row" binding:"required"`
	Col          int    `json:"col" binding:"required"`
	Layer        int    `json:"layer" binding:"required"`
	OccupantType string `json:"occupant_type" binding:"required"`
	OccupantID   int64  `json:"occupant_id"`
	// OccupantCode 是跨端可靠标识（栈板编码 / 料车号）；occupant_id 仍接受，
	// 用于本地页面的历史调用，但上行只带编码。
	OccupantCode string `json:"occupant_code"`
	LotID        *int64 `json:"lot_id"`
}

func (h *handler) inbound(c *gin.Context) {
	warehouseID, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var req inboundReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}
	if req.OccupantID <= 0 && req.OccupantCode == "" {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "缺少 occupant_id 或 occupant_code"})
		return
	}

	occurred := time.Now()
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var slot model.WarehouseSlot
		if err := tx.Where("warehouse_id = ? AND row_no = ? AND col_no = ? AND layer_no = ?",
			warehouseID, req.Row, req.Col, req.Layer).First(&slot).Error; err != nil {
			return err
		}
		if slot.Status != "empty" && slot.Status != "reserved" {
			return errSlotUnavailable
		}

		// 本地写库与 outbox 入队同一事务：现场看到的"已入库"必须和
		// 中心收到的入库事实一致，不能一半成一半不成。
		var occupantID any
		if req.OccupantID > 0 {
			occupantID = req.OccupantID
		}
		if err := tx.Model(&slot).Updates(map[string]any{
			"status":        "occupied",
			"occupant_type": req.OccupantType,
			"occupant_id":   occupantID,
			"occupant_code": req.OccupantCode,
			"lot_id":        req.LotID,
			"updated_at":    time.Now(),
			"rev":           gorm.Expr("rev + 1"),
		}).Error; err != nil {
			return err
		}

		code, err := h.warehouseCode(tx, warehouseID)
		if err != nil {
			return err
		}
		lotCode, err := h.lotCode(tx, req.LotID)
		if err != nil {
			return err
		}
		return outbox.Enqueue(tx, h.edgeID, outbox.EventWarehouseIn,
			warehouseKey(code, req.Row, req.Col, req.Layer), slot.Rev, map[string]any{
				"warehouse_code": code,
				"row":            req.Row,
				"col":            req.Col,
				"layer":          req.Layer,
				"occupant_type":  req.OccupantType,
				"occupant_code":  req.OccupantCode,
				"lot_code":       lotCode,
				"occurred_at":    occurred.Format(time.RFC3339),
			})
	})
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "slot not found"})
		case errors.Is(err, errSlotUnavailable):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: "slot not available"})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0})
}

type outboundReq struct {
	Row   int `json:"row" binding:"required"`
	Col   int `json:"col" binding:"required"`
	Layer int `json:"layer" binding:"required"`
}

func (h *handler) outbound(c *gin.Context) {
	warehouseID, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var req outboundReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}

	occurred := time.Now()
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var slot model.WarehouseSlot
		if err := tx.Where("warehouse_id = ? AND row_no = ? AND col_no = ? AND layer_no = ?",
			warehouseID, req.Row, req.Col, req.Layer).First(&slot).Error; err != nil {
			return err
		}
		if slot.Status != "occupied" {
			return errSlotEmpty
		}

		// 出库失败必须报错：返回 200 会让现场以为货已出库，实际库位仍占用，
		// 后续入库会被误判为"库位不可用"。
		if err := tx.Model(&slot).Updates(map[string]any{
			"status":        "empty",
			"occupant_type": "",
			"occupant_id":   nil,
			"occupant_code": "",
			"lot_id":        nil,
			"updated_at":    time.Now(),
			"rev":           gorm.Expr("rev + 1"),
		}).Error; err != nil {
			return err
		}

		code, err := h.warehouseCode(tx, warehouseID)
		if err != nil {
			return err
		}
		return outbox.Enqueue(tx, h.edgeID, outbox.EventWarehouseOut,
			warehouseKey(code, req.Row, req.Col, req.Layer), slot.Rev, map[string]any{
				"warehouse_code": code,
				"row":            req.Row,
				"col":            req.Col,
				"layer":          req.Layer,
				"occurred_at":    occurred.Format(time.RFC3339),
			})
	})
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "slot not found"})
		case errors.Is(err, errSlotEmpty):
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: "slot is not occupied"})
		default:
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0})
}

// warehouseCode 取本地仓库编码，作为跨端上行定位键。
func (h *handler) warehouseCode(tx *gorm.DB, warehouseID int64) (string, error) {
	var wh model.Warehouse
	if err := tx.Select("code").First(&wh, warehouseID).Error; err != nil {
		return "", err
	}
	return wh.Code, nil
}

// lotCode 把本地批次 id 翻成批号；未选批次时返回空串。
func (h *handler) lotCode(tx *gorm.DB, lotID *int64) (string, error) {
	if lotID == nil || *lotID <= 0 {
		return "", nil
	}
	var lot model.Lot
	if err := tx.Select("code").First(&lot, *lotID).Error; err != nil {
		return "", err
	}
	return lot.Code, nil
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

// listTrolleys 返回料车列表，供仓库工位的"待入库料车"使用。
//
// 仓库工位页面要调 /trolleys，但插件原来没注册这个路由 —— 页面拿到 404，
// 列表静默为空，现场看不到待入库的料车。Trolley 模型本来就在本插件的
// Models() 里（仓储要按料车批次查库位），补一个只读查询即可。
func (h *handler) listTrolleys(c *gin.Context) {
	status := c.Query("status")
	var trolleys []model.Trolley
	q := h.db.Model(&model.Trolley{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Order("id DESC").Limit(100).Find(&trolleys)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"total": len(trolleys), "items": trolleys,
	}})
}
