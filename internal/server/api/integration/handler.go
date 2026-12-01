// Package integration 提供 ERP 对外只读拉取 API（/api/v1/integration/v1）。
//
// 与 /api/v1/edge 的共享 API Key、/api/v1 内部 GET 完全隔离：
// 客户凭证单独配置、单独校验，内部页面接口的匿名 GET 不在本批收紧。
package integration

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/igh-platform/igh-platform/internal/server/middleware"
	"github.com/igh-platform/igh-platform/internal/server/service"
)

// GroupPath 是路由组的固定前缀。客户文档按它写死。
const GroupPath = "/integration/v1"

type Handler struct {
	svc *service.IntegrationService
}

// Mount 在启用时注册路由组，返回是否注册。
//
// 未启用时整组不注册（访问 404），而不是挂一个永远 401 的路由：
// 对外接口的存在与否本身就应该是可关闭的，现场没开通时不该留下
// 一个可探测的鉴权端点。
func Mount(v1 *gin.RouterGroup, db *gorm.DB, cfg service.IntegrationConfig) bool {
	if !cfg.Enabled {
		return false
	}
	h := &Handler{svc: service.NewIntegrationService(db, cfg)}
	h.register(v1, cfg)
	return true
}

func (h *Handler) register(v1 *gin.RouterGroup, cfg service.IntegrationConfig) {
	g := v1.Group(GroupPath, middleware.IntegrationAuth(cfg))
	g.GET("/meta", middleware.RequireScope("meta"), h.meta)
	g.GET("/lots", middleware.RequireScope("lots"), h.lots)
	g.GET("/doffings", middleware.RequireScope("doffings"), h.doffings)
	g.GET("/bobbins", middleware.RequireScope("bobbins"), h.bobbins)
	g.GET("/pallets", middleware.RequireScope("pallets"), h.pallets)
	g.GET("/trolleys", middleware.RequireScope("trolleys"), h.trolleys)
}

// --- 统一响应 ---

type envelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func respondOK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, envelope{Code: 0, Message: "ok", Data: data})
}

func respondErr(c *gin.Context, status int, msg string) {
	c.JSON(status, envelope{Code: status, Message: msg})
}

func pageData(items any, nextCursor string, hasMore bool) gin.H {
	return gin.H{
		"items":       items,
		"next_cursor": nextCursor,
		"has_more":    hasMore,
		"server_time": service.FormatIntegrationTime(time.Now()),
	}
}

// --- 查询参数 ---

type listParams struct {
	since  *time.Time
	cursor *service.IntegrationCursor
	limit  int
}

// parseListParams 解析 since/cursor/limit。
//
// 参数错误一律 400 而不是"回退默认值"：客户把游标写坏时静默重头拉，
// 会重复处理整批数据；明确报错才能让对方修请求。
func parseListParams(c *gin.Context) (listParams, bool) {
	var p listParams

	if raw := c.Query("since"); raw != "" {
		t, err := service.ParseIntegrationTime(raw)
		if err != nil {
			respondErr(c, http.StatusBadRequest, err.Error())
			return p, false
		}
		p.since = &t
	}
	if raw := c.Query("cursor"); raw != "" {
		cur, err := service.DecodeIntegrationCursor(raw)
		if err != nil {
			respondErr(c, http.StatusBadRequest, "invalid cursor: "+err.Error())
			return p, false
		}
		p.cursor = &cur
	}
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			respondErr(c, http.StatusBadRequest, "invalid limit: "+raw)
			return p, false
		}
		p.limit = n // <=0 交给 NormalizeIntegrationLimit 取默认
	}
	return p, true
}

// --- 资源 ---

func (h *Handler) meta(c *gin.Context) {
	respondOK(c, gin.H{
		"resources": []gin.H{
			{"name": "lots", "watermark": "updated_at", "incremental": true, "cursor": true,
				"filters": []string{"status"}},
			{"name": "doffings", "watermark": "created_at", "incremental": true, "cursor": true,
				"filters": []string{"lot_code"}},
			{"name": "bobbins", "watermark": "updated_at", "incremental": true, "cursor": true,
				"filters": []string{"lot_code", "status"}},
			{"name": "pallets", "watermark": "created_at", "incremental": true, "cursor": true,
				"filters": []string{"lot_code"}},
			// trolleys 是快照：剩余锭数/状态读时派生，没有可用的增量水位。
			{"name": "trolleys", "watermark": "", "incremental": false, "cursor": false,
				"snapshot": true, "filters": []string{"lot_code"}},
		},
		"time_format":   service.IntegrationTimeLayout,
		"timezone":      "+08:00",
		"limit_default": service.IntegrationDefaultLimit,
		"max_limit":     service.IntegrationMaxLimit,
		"server_time":   service.FormatIntegrationTime(time.Now()),
	})
}

func (h *Handler) lots(c *gin.Context) {
	p, ok := parseListParams(c)
	if !ok {
		return
	}
	page, err := h.svc.ListLots(p.since, p.cursor, p.limit, c.Query("status"))
	if err != nil {
		respondErr(c, http.StatusInternalServerError, err.Error())
		return
	}
	respondOK(c, pageData(page.Items, page.NextCursor, page.HasMore))
}

func (h *Handler) doffings(c *gin.Context) {
	p, ok := parseListParams(c)
	if !ok {
		return
	}
	page, err := h.svc.ListDoffings(p.since, p.cursor, p.limit, c.Query("lot_code"))
	if err != nil {
		respondErr(c, http.StatusInternalServerError, err.Error())
		return
	}
	respondOK(c, pageData(page.Items, page.NextCursor, page.HasMore))
}

func (h *Handler) bobbins(c *gin.Context) {
	p, ok := parseListParams(c)
	if !ok {
		return
	}
	page, err := h.svc.ListBobbins(p.since, p.cursor, p.limit, c.Query("lot_code"), c.Query("status"))
	if err != nil {
		respondErr(c, http.StatusInternalServerError, err.Error())
		return
	}
	respondOK(c, pageData(page.Items, page.NextCursor, page.HasMore))
}

func (h *Handler) pallets(c *gin.Context) {
	p, ok := parseListParams(c)
	if !ok {
		return
	}
	page, err := h.svc.ListPallets(p.since, p.cursor, p.limit, c.Query("lot_code"))
	if err != nil {
		respondErr(c, http.StatusInternalServerError, err.Error())
		return
	}
	respondOK(c, pageData(page.Items, page.NextCursor, page.HasMore))
}

// trolleys 是快照分页，不提供游标。
func (h *Handler) trolleys(c *gin.Context) {
	page := 1
	if raw := c.Query("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			respondErr(c, http.StatusBadRequest, "invalid page: "+raw)
			return
		}
		page = n
	}
	pageSize := 0
	if raw := c.Query("page_size"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			respondErr(c, http.StatusBadRequest, "invalid page_size: "+raw)
			return
		}
		pageSize = n
	}
	if pageSize <= 0 || pageSize > service.IntegrationTrolleyMaxPageSize {
		pageSize = service.IntegrationTrolleyMaxPageSize
	}
	if page < 1 {
		page = 1
	}

	items, total, err := h.svc.ListTrolleySnapshot(c.Query("lot_code"), page, pageSize)
	if err != nil {
		respondErr(c, http.StatusInternalServerError, err.Error())
		return
	}
	respondOK(c, gin.H{
		"items":       items,
		"next_cursor": "",
		"has_more":    int64(page)*int64(pageSize) < total,
		"server_time": service.FormatIntegrationTime(time.Now()),
		"total":       total,
		"page":        page,
		"page_size":   pageSize,
	})
}
