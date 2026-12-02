package order

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

type Handler struct {
	svc *service.OrderService
}

func NewHandler(svc *service.OrderService) *Handler {
	return &Handler{svc: svc}
}

func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, mw ...gin.HandlerFunc) {
	g := rg.Group("", mw...)
	g.GET("/picking-orders", h.listPickingOrders)
	g.POST("/picking-orders", h.createPickingOrder)
	g.PUT("/picking-orders/:id/start", h.startPickingOrder)
	g.PUT("/picking-orders/:id/complete", h.completePickingOrder)

	g.GET("/packing-orders", h.listPackingOrders)
	g.POST("/packing-orders", h.createPackingOrder)
	g.PUT("/packing-orders/:id/start", h.startPackingOrder)
	g.PUT("/packing-orders/:id/complete", h.completePackingOrder)

	g.GET("/pallets", h.listPallets)
}

func (h *Handler) listPickingOrders(c *gin.Context) {
	lotID, _ := strconv.ParseInt(c.Query("lot_id"), 10, 64)
	page, pageSize := parsePagination(c)
	orders, total, err := h.svc.ListPickingOrders(lotID, c.Query("status"), page, pageSize)
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: gin.H{"items": orders, "total": total}})
}

func (h *Handler) createPickingOrder(c *gin.Context) {
	var order model.PickingOrder
	if err := c.ShouldBindJSON(&order); err != nil {
		c.JSON(400, types.Response{Code: 400, Message: err.Error()})
		return
	}
	if err := h.svc.CreatePickingOrder(&order); err != nil {
		// 重复单号是调用方能修正的输入问题，不该报 500。
		if errors.Is(err, service.ErrPickingCodeExists) {
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
			return
		}
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(201, types.Response{Code: 0, Data: order})
}

func (h *Handler) startPickingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := h.svc.StartPickingOrder(id); err != nil {
		writeOrderError(c, err)
		return
	}
	c.JSON(200, types.Response{Code: 0})
}

func (h *Handler) completePickingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := h.svc.CompletePickingOrder(id); err != nil {
		writeOrderError(c, err)
		return
	}
	c.JSON(200, types.Response{Code: 0})
}

func (h *Handler) listPackingOrders(c *gin.Context) {
	lotID, _ := strconv.ParseInt(c.Query("lot_id"), 10, 64)
	page, pageSize := parsePagination(c)
	orders, total, err := h.svc.ListPackingOrders(lotID, c.Query("status"), page, pageSize)
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: gin.H{"items": orders, "total": total}})
}

func (h *Handler) createPackingOrder(c *gin.Context) {
	var order model.PackingOrder
	if err := c.ShouldBindJSON(&order); err != nil {
		c.JSON(400, types.Response{Code: 400, Message: err.Error()})
		return
	}
	if err := h.svc.CreatePackingOrder(&order); err != nil {
		// 重复单号是调用方能修正的输入问题，不该报 500 让现场以为服务坏了。
		if errors.Is(err, service.ErrPackingCodeExists) {
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
			return
		}
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(201, types.Response{Code: 0, Data: order})
}

func (h *Handler) startPackingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := h.svc.StartPackingOrder(id); err != nil {
		writeOrderError(c, err)
		return
	}
	c.JSON(200, types.Response{Code: 0})
}

func (h *Handler) completePackingOrder(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := h.svc.CompletePackingOrder(id); err != nil {
		writeOrderError(c, err)
		return
	}
	c.JSON(200, types.Response{Code: 0})
}

// writeOrderError 统一映射订单操作错误。
//
// 状态冲突（含未知 id）返回 409：请求本身合法，只是与资源当前状态不符，
// 调用方应刷新后重试；其余错误才是真实的服务端故障，保留 500。
func writeOrderError(c *gin.Context, err error) {
	if errors.Is(err, service.ErrOrderStateConflict) {
		c.JSON(http.StatusConflict, types.Response{Code: 409, Message: "订单状态已变更或订单不存在，请刷新后重试"})
		return
	}
	c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
}

func (h *Handler) listPallets(c *gin.Context) {
	lotID, _ := strconv.ParseInt(c.Query("lot_id"), 10, 64)
	page, pageSize := parsePagination(c)
	pallets, total, err := h.svc.ListPallets(lotID, c.Query("status"), page, pageSize)
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: gin.H{"items": pallets, "total": total}})
}

func parsePagination(c *gin.Context) (int, int) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	return page, pageSize
}
