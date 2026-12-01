package erp

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

type Handler struct {
	svc *service.ERPService
}

func NewHandler(svc *service.ERPService) *Handler {
	return &Handler{svc: svc}
}

func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, mw ...gin.HandlerFunc) {
	g := rg.Group("", mw...)
	g.GET("/erp/status", h.status)
	g.GET("/erp/queue", h.listQueue)
	g.POST("/erp/retry", h.retryFailed)
	g.POST("/erp/process", h.processQueue)
}

func (h *Handler) status(c *gin.Context) {
	data := gin.H{"enabled": h.svc.IsEnabled()}
	// 推送通道已废弃：现场只应使用 /api/v1/integration/v1 的只读拉取。
	// 在状态接口里显式标注，管理页据此显示横幅，避免继续按"要写客户库"理解。
	data["deprecated"] = true
	data["deprecated_note"] = "ERP 推送已废弃，仅保留只读拉取 API（/api/v1/integration/v1）"
	data["mode"] = h.svc.Mode()
	// 计数取不到时保持零值而不是整页 500：ERP 页面仍应能打开，
	// 让现场看到「已启用但统计不可用」比一个打不开的页面好判断。
	if stats, err := h.svc.QueueStats(); err == nil {
		data["total"] = stats["pending"] + stats["failed"] + stats["dead"] + stats["sent"]
		data["pending"] = stats["pending"]
		// dead 是「人工介入后才继续」的状态，对现场而言它就是失败，
		// 归入失败计数并让重试按钮可见。
		data["failed"] = stats["failed"] + stats["dead"]
	}
	c.JSON(200, types.Response{Code: 0, Data: data})
}

func (h *Handler) listQueue(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	items, total, err := h.svc.ListQueue(c.Query("status"), page, pageSize)
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: gin.H{"items": items, "total": total}})
}

func (h *Handler) retryFailed(c *gin.Context) {
	count, err := h.svc.RetryFailed()
	if err != nil {
		c.JSON(500, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(200, types.Response{Code: 0, Data: gin.H{"retried": count}})
}

func (h *Handler) processQueue(c *gin.Context) {
	go h.svc.ProcessQueue()
	c.JSON(200, types.Response{Code: 0, Message: "processing"})
}
