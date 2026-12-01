package warehouse

import (
	"errors"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
)

type Handler struct {
	svc *service.WarehouseService
	// archiveDays 是 edge_events 的归档保留天数，随响应一起返回，
	// 前端据此标注"不是永久台账"，避免被当成完整历史。
	archiveDays int
}

func NewHandler(svc *service.WarehouseService, archiveDays int) *Handler {
	if archiveDays <= 0 {
		// 与 configs/project.yaml 的默认值一致；配置缺省时不能让前端看到 0 天。
		archiveDays = 30
	}
	return &Handler{svc: svc, archiveDays: archiveDays}
}

func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, mw ...gin.HandlerFunc) {
	g := rg.Group("", mw...)
	g.GET("/warehouses", h.listWarehouses)
	g.GET("/warehouses/:id", h.getWarehouse)
	g.POST("/warehouses", h.createWarehouse)
	g.GET("/warehouses/:id/slots", h.getSlots)
	g.GET("/warehouses/:id/stats", h.getStats)
	g.GET("/warehouses/:id/movements", h.getMovements)
	g.POST("/warehouses/:id/allocate", h.allocateSlot)
	// 手动出入库：边端插件一直有，中心此前漏注册。
	// 中心托管的前端（vite 3000 代理到 8101）也有仓库工位页，
	// 缺这两条时现场点"手动入库/出库"直接 404，账面与实物对不上。
	g.POST("/warehouses/:id/inbound", h.inbound)
	g.POST("/warehouses/:id/outbound", h.outbound)
}

func (h *Handler) listWarehouses(c *gin.Context) {
	whs, err := h.svc.ListWarehouses()
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: whs})
}

func (h *Handler) getWarehouse(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	wh, err := h.svc.GetWarehouse(id)
	if err != nil {
		c.JSON(404, types.Response{Code: 404, Message: "warehouse not found"})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: wh})
}

func (h *Handler) createWarehouse(c *gin.Context) {
	var wh model.Warehouse
	if err := c.ShouldBindJSON(&wh); err != nil {
		c.JSON(400, types.Response{Code: 400, Message: err.Error()})
		return
	}
	if err := h.svc.CreateWarehouse(&wh); err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(201, types.Response{Code: 0, Data: wh})
}

func (h *Handler) getSlots(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	slots, err := h.svc.GetSlots(id, c.Query("status"))
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: slots})
}

func (h *Handler) getStats(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	stats, err := h.svc.GetSlotStats(id)
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: stats})
}

// getMovements 返回 PLC 触发的出入库事件（只读）。
//
// 返回 {items,total,source,archive_days}：
//   - items 为空是正常空态（现场可能从未产生过 PLC 事件），不是错误；
//   - source/archive_days 让前端如实标注数据来源与保留期。
func (h *Handler) getMovements(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, types.Response{Code: 400, Message: "invalid warehouse id"})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	items, err := h.svc.ListMovements(id, limit)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(404, types.Response{Code: 404, Message: "warehouse not found"})
			return
		}
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: gin.H{
		"items":        items,
		"total":        len(items),
		"source":       "edge_events",
		"archive_days": h.archiveDays,
	}})
}

func (h *Handler) allocateSlot(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	slot, err := h.svc.AllocateSlot(id)
	if err != nil {
		c.JSON(409, types.Response{Code: 409, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: slot})
}

// inboundReq / outboundReq 与边端插件保持同一请求形状：
// 前端只写一套调用代码，两端都能用。
type inboundReq struct {
	Row          int    `json:"row" binding:"required"`
	Col          int    `json:"col" binding:"required"`
	Layer        int    `json:"layer" binding:"required"`
	OccupantType string `json:"occupant_type" binding:"required"`
	OccupantID   int64  `json:"occupant_id" binding:"required"`
	OccupantCode string `json:"occupant_code"`
	LotID        *int64 `json:"lot_id"`
}

type outboundReq struct {
	Row   int `json:"row" binding:"required"`
	Col   int `json:"col" binding:"required"`
	Layer int `json:"layer" binding:"required"`
}

// resolveWarehouseCode 把路径里的 id 换成 service 需要的 warehouse code。
//
// service.Inbound/Outbound 按 code 定位库位（与边端一致），而路由用 id。
// 多一次查询，但换来两端同一套业务校验与错误语义。
func (h *Handler) resolveWarehouseCode(id int64) (string, error) {
	wh, err := h.svc.GetWarehouse(id)
	if err != nil {
		return "", err
	}
	return wh.Code, nil
}

func (h *Handler) inbound(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var req inboundReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, types.Response{Code: 400, Message: err.Error()})
		return
	}
	code, err := h.resolveWarehouseCode(id)
	if err != nil {
		c.JSON(404, types.Response{Code: 404, Message: "warehouse not found"})
		return
	}
	lotID := int64(0)
	if req.LotID != nil {
		lotID = *req.LotID
	}
	if err := h.svc.Inbound(code, req.Row, req.Col, req.Layer,
		req.OccupantType, req.OccupantID, lotID, req.OccupantCode); err != nil {
		// 库位不存在 → 404；库位已被占用 → 409。与边端插件的区分一致，
		// 现场看到的提示才不会两端不一。
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(404, types.Response{Code: 404, Message: "slot not found"})
			return
		}
		c.JSON(409, types.Response{Code: 409, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0})
}

func (h *Handler) outbound(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var req outboundReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, types.Response{Code: 400, Message: err.Error()})
		return
	}
	code, err := h.resolveWarehouseCode(id)
	if err != nil {
		c.JSON(404, types.Response{Code: 404, Message: "warehouse not found"})
		return
	}
	if err := h.svc.Outbound(code, req.Row, req.Col, req.Layer); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(404, types.Response{Code: 404, Message: "slot not found"})
			return
		}
		c.JSON(409, types.Response{Code: 409, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0})
}
