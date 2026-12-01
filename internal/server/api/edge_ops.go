package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
)

// handleEdgeOpsBatch 接收边端手工操作上行。
//
// 与 PLC 事件通道的 /upload/batch 并行存在，互不复用：
// 事件通道是"至少一次投递的 PLC 事实"，这里是"需要可靠落地的人工操作"，
// 状态语义不同（applied/superseded/conflict/retryable）。
//
// 返回值约定：
//   - 400：批次格式错误（body 本身不合法），边端应视为程序缺陷
//   - 401：API Key 失败（中间件）
//   - 200：逐条裁决在 data.results 里；单条 retryable 不影响整批
func handleEdgeOpsBatch(db *gorm.DB) gin.HandlerFunc {
	svc := service.NewEdgeOpService(db)
	return func(c *gin.Context) {
		var req struct {
			EdgeID string `json:"edge_id" binding:"required"`
			Ops    []struct {
				OpKey      string          `json:"op_key" binding:"required"`
				EventType  string          `json:"event_type" binding:"required"`
				BizKey     string          `json:"biz_key"`
				BizRev     int64           `json:"biz_rev"`
				OccurredAt time.Time       `json:"occurred_at"`
				Payload    json.RawMessage `json:"payload"`
			} `json:"ops" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "invalid request: " + err.Error()})
			return
		}

		inputs := make([]service.OpsInput, len(req.Ops))
		for i, op := range req.Ops {
			inputs[i] = service.OpsInput{
				OpKey:      op.OpKey,
				EventType:  op.EventType,
				BizKey:     op.BizKey,
				BizRev:     op.BizRev,
				OccurredAt: op.OccurredAt,
				Payload:    op.Payload,
			}
		}
		results := svc.ProcessBatch(req.EdgeID, inputs)
		c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"results": results}})
	}
}

// handleEdgeOpsDead 只读列出需要人工核对的冲突/无效操作。
//
// 不返回 result_json 与原始 payload：现场需要的只是"哪一条、什么错"，
// 详情通过对应业务表查，避免把边端业务快照扩散到管理端日志/页面。
func handleEdgeOpsDead(db *gorm.DB) gin.HandlerFunc {
	svc := service.NewEdgeOpService(db)
	return func(c *gin.Context) {
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
		rows, err := svc.ListDead(c.Query("edge_id"), limit)
		if err != nil {
			c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
			return
		}
		items := make([]gin.H, 0, len(rows))
		for _, r := range rows {
			items = append(items, gin.H{
				"id":           r.ID,
				"edge_id":      r.EdgeID,
				"op_key":       r.OpKey,
				"event_type":   r.EventType,
				"biz_key":      r.BizKey,
				"biz_rev":      r.BizRev,
				"status":       r.Status,
				"error":        r.Error,
				"occurred_at":  r.OccurredAt,
				"received_at":  r.ReceivedAt,
				"processed_at": r.ProcessedAt,
			})
		}
		c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"total": len(items), "items": items}})
	}
}
