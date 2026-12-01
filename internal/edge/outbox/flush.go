package outbox

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/igh-platform/igh-platform/internal/edge/handler"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
)

// 退避参数：1s 起，逐次翻倍，上限 5min。
//
// 断网是常态而不是异常：上限必须足够大，避免几千条积压时每 1s 打一次
// 无成效的请求；但也不能无限增长，网络恢复后要能在几分钟内自然追上。
const maxBackoff = 5 * time.Minute

// defaultMaxAttempts 是"业务键暂时查不到"转为 dead 的阈值。
//
// 只对 retryable（中心认得格式、但主数据还没到）生效；网络/5xx 失败
// 永远留 pending——那不是业务问题，恢复后必须补传。
const defaultMaxAttempts = 20

// Transport 是上行需要的唯一能力：提交一批 op 并拿回逐条裁决。
type Transport interface {
	PostOps(edgeID string, ops []handler.OpUpload) ([]handler.OpResult, error)
}

// Flusher 负责把 edge_outbox 里的 pending 操作推送到中心。
type Flusher struct {
	db          *gorm.DB
	transport   Transport
	edgeID      string
	now         func() time.Time
	maxAttempts int
	batchSize   int
}

func NewFlusher(db *gorm.DB, transport Transport, edgeID string) *Flusher {
	return &Flusher{
		db:          db,
		transport:   transport,
		edgeID:      edgeID,
		now:         time.Now,
		maxAttempts: defaultMaxAttempts,
		batchSize:   200,
	}
}

// Status 是积压概览，供边端 /edge/outbox/status 使用。
type Status struct {
	Pending         int64      `json:"pending"`
	Dead            int64      `json:"dead"`
	OldestPendingAt *time.Time `json:"oldest_pending_at,omitempty"`
	// DeadItems 给出最近几条需要人工核对的记录（含原因）。
	// 只带定位信息，不带 payload：现场要的是"哪一条、为什么没成"。
	DeadItems []DeadItem `json:"dead_items,omitempty"`
}

// DeadItem 是一条 dead 操作的摘要。
type DeadItem struct {
	OpKey     string `json:"op_key"`
	EventType string `json:"event_type"`
	BizKey    string `json:"biz_key"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error,omitempty"`
}

// Flush 发送一批到期 pending 操作，返回本批处理的条数。
//
// 返回 error 仅代表"这一批没送出去"（网络/5xx），调用方保持 pending 等下一轮；
// 单条的 retryable/conflict 不影响整批，逐条落状态。
func (f *Flusher) Flush() (int, error) {
	now := f.now()
	var ops []Op
	if err := f.db.Where("status = ? AND next_attempt_at <= ?", StatusPending, now).
		Order("id ASC").Limit(f.batchSize).Find(&ops).Error; err != nil {
		return 0, err
	}
	if len(ops) == 0 {
		return 0, nil
	}

	uploads := make([]handler.OpUpload, len(ops))
	for i, op := range ops {
		uploads[i] = handler.OpUpload{
			OpKey:      op.OpKey,
			EventType:  op.EventType,
			BizKey:     op.BizKey,
			BizRev:     op.BizRev,
			OccurredAt: op.CreatedAt,
			Payload:    json.RawMessage(op.Payload),
		}
	}

	results, err := f.transport.PostOps(f.edgeID, uploads)
	if err != nil {
		// 网络/5xx：整批留 pending，指数退避。绝不能标 dead，
		// 那些是"暂时送不到"，不是"送不到也没关系"。
		for _, op := range ops {
			f.retry(op, err.Error(), now, false)
		}
		logger.L.Warnw("outbox flush failed, will retry",
			"count", len(ops), "error", err)
		return 0, err
	}

	f.applyResults(ops, results, now)
	return len(ops), nil
}

func (f *Flusher) applyResults(ops []Op, results []handler.OpResult, now time.Time) {
	byKey := make(map[string]handler.OpResult, len(results))
	for _, r := range results {
		byKey[r.OpKey] = r
	}

	for _, op := range ops {
		r, ok := byKey[op.OpKey]
		if !ok {
			f.retry(op, "中心未返回该 op 的结果", now, true)
			continue
		}
		switch r.Status {
		case "applied", "superseded":
			f.applyAck(op, r)
			if err := f.db.Delete(&Op{}, op.ID).Error; err != nil {
				logger.L.Warnw("outbox: 删除已上行操作失败", "op_key", op.OpKey, "error", err)
			}
		case "conflict", "dead":
			// 永久性状态冲突：停止重试，留给现场人工核对。
			f.db.Model(&Op{}).Where("id = ?", op.ID).Updates(map[string]any{
				"status":     StatusDead,
				"last_error": r.Error,
			})
		case "retryable":
			f.retry(op, r.Error, now, true)
		default:
			f.retry(op, fmt.Sprintf("未知状态 %q", r.Status), now, true)
		}
	}
}

// retry 递增尝试次数并安排下一次时间。
//
// mayDie 为 true 时，达到 maxAttempts 转 dead（业务键一直查不到）；
// 为 false（网络/5xx）时永远保持 pending。
func (f *Flusher) retry(op Op, msg string, now time.Time, mayDie bool) {
	attempts := op.Attempts + 1
	updates := map[string]any{
		"attempts":        attempts,
		"last_error":      msg,
		"next_attempt_at": now.Add(backoff(attempts)),
	}
	if mayDie && attempts >= f.maxAttempts {
		updates["status"] = StatusDead
		logger.L.Errorw("outbox: 操作重试超限，转 dead 等待人工处理",
			"op_key", op.OpKey, "event", op.EventType, "attempts", attempts, "error", msg)
	}
	if err := f.db.Model(&Op{}).Where("id = ?", op.ID).Updates(updates).Error; err != nil {
		logger.L.Warnw("outbox: 更新重试状态失败", "op_key", op.OpKey, "error", err)
	}
}

func backoff(attempts int) time.Duration {
	if attempts < 1 {
		return time.Second
	}
	d := time.Second
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	return d
}

// applyAck 把中心裁决回传给本地行（只动派生列与 rev）。
//
// 事实列（判级/重量）在本地事务里已写入；中心回传的是"重算后的派生结果"
// 与权威 rev。仅当中心 rev 更大时才覆盖，避免倒灌旧值。
func (f *Flusher) applyAck(op Op, r handler.OpResult) {
	if len(r.Result) == 0 || op.BizKey == "" {
		return
	}
	switch op.EventType {
	case EventSortingSet, EventWeighingSet:
		var res struct {
			Rev         int64  `json:"rev"`
			FinalGrade  string `json:"final_grade"`
			WeightGrade string `json:"weight_grade"`
		}
		if err := json.Unmarshal(r.Result, &res); err != nil || res.Rev == 0 {
			return
		}
		updates := map[string]any{"rev": res.Rev}
		if res.FinalGrade != "" {
			updates["final_grade"] = res.FinalGrade
		}
		if op.EventType == EventWeighingSet && res.WeightGrade != "" {
			updates["weight_grade"] = res.WeightGrade
		}
		if err := f.db.Model(&model.Bobbin{}).
			Where("code = ? AND rev < ?", op.BizKey, res.Rev).
			Updates(updates).Error; err != nil {
			logger.L.Warnw("outbox: 应用判级/称重回执失败", "biz_key", op.BizKey, "error", err)
		}
	}
}

// Status 汇总积压情况。
func (f *Flusher) Status() (Status, error) {
	var st Status
	if err := f.db.Model(&Op{}).Where("status = ?", StatusPending).Count(&st.Pending).Error; err != nil {
		return st, err
	}
	if err := f.db.Model(&Op{}).Where("status = ?", StatusDead).Count(&st.Dead).Error; err != nil {
		return st, err
	}
	var dead []Op
	if err := f.db.Where("status = ?", StatusDead).Order("id DESC").Limit(20).Find(&dead).Error; err != nil {
		return st, err
	}
	for _, op := range dead {
		st.DeadItems = append(st.DeadItems, DeadItem{
			OpKey:     op.OpKey,
			EventType: op.EventType,
			BizKey:    op.BizKey,
			Attempts:  op.Attempts,
			LastError: op.LastError,
		})
	}
	var oldest *time.Time
	var row struct{ CreatedAt time.Time }
	err := f.db.Model(&Op{}).Select("created_at").Where("status = ?", StatusPending).
		Order("id ASC").Limit(1).Scan(&row).Error
	if err == nil && !row.CreatedAt.IsZero() {
		oldest = &row.CreatedAt
	}
	st.OldestPendingAt = oldest
	return st, nil
}
