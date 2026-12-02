package outbox

import (
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 边端手工操作上行的事件类型。
//
// 与中心 EdgeOpService 的解析分支一一对应；两端各维护一份常量，
// 名字写错只会得到 honest 的 retryable/dead，而不会静默写错数据。
const (
	EventSortingSet   = "sorting.set"
	EventWeighingSet  = "weighing.set"
	EventTrolleyLoad  = "trolley.load"
	EventWarehouseIn  = "warehouse.in"
	EventWarehouseOut = "warehouse.out"

	// 包装单建单 / 开始 / 完成。与中心 EdgeOpService 的解析分支一一对应：
	// create 的 biz_key=订单编码、rev=0，complete 的 biz_key=同一编码、rev=1，
	// start 的 biz_key=同一编码、rev=2。同一编码的三种事实靠 rev 落到不同
	// op_key，互不覆盖；顺序不保证，中心按"查不到就 retryable"等建单先到。
	EventPackingOrderCreate   = "packing_order.create"
	EventPackingOrderComplete = "packing_order.complete"
	EventPackingOrderStart    = "packing_order.start"

	// 拣选单建单 / 开工 / 完成，rev 约定与包装单相同（create=0/complete=1/start=2）。
	// 中心只按编码幂等落状态，绝不收边端自增 id。
	EventPickingOrderCreate   = "picking_order.create"
	EventPickingOrderStart    = "picking_order.start"
	EventPickingOrderComplete = "picking_order.complete"

	// 手工补录一垛。PLC 出垛走事件通道（packing_complete），
	// 包装工位页面手工完成走这里：两条入口都要让中心拿到"这垛归属哪张单"，
	// 否则中心只能看到一张永远 0 进度的包装单。
	EventPalletComplete = "pallet.complete"
)

// 行状态。
const (
	StatusPending = "pending"
	StatusSent    = "sent"
	StatusDead    = "dead"
)

// Op 是一条待上行的手工操作。
//
// 与 PLC 事件通道的关键区别：
//   - 与业务写同事务入队：业务回滚则这条也不存在；
//   - op_key 由业务事实确定性生成，重传不产生第二条；
//   - 有 pending/dead 语义：网络失败继续留队，状态冲突转 dead 交人工核对。
type Op struct {
	ID        int64  `gorm:"primaryKey" json:"id"`
	OpKey     string `gorm:"size:220;not null;uniqueIndex" json:"op_key"`
	EventType string `gorm:"size:32;not null;index" json:"event_type"`
	BizKey    string `gorm:"size:220;index" json:"biz_key"`
	BizRev    int64  `json:"biz_rev"`
	Payload   string `gorm:"type:text" json:"payload"`
	Status    string `gorm:"size:16;not null;index;default:pending" json:"status"`
	Attempts  int    `gorm:"not null;default:0" json:"attempts"`
	// NextAttemptAt 是下次允许发送的时间，指数退避的落点。
	NextAttemptAt time.Time  `gorm:"index;not null" json:"next_attempt_at"`
	LastError     string     `gorm:"type:text" json:"last_error,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
}

func (Op) TableName() string { return "edge_outbox" }

// OpKey 按业务事实生成确定性键。
//
// 同一业务事实（同样的 edge、事件类型、业务键与基础版本）重复提交
// 必须得到同一个 key，中心据此幂等：已处理直接回放结果，绝不做二次副作用。
//
// 追加型事实（装车）没有"行版本"可比较，调用方用 occurred_at 的
// UnixNano 作为 bizRev——同一时刻同一业务键只可能有一次装车。
func OpKey(edgeID, eventType, bizKey string, bizRev int64) string {
	return fmt.Sprintf("%s|%s|%s|%d", edgeID, eventType, bizKey, bizRev)
}

// Enqueue 在给定事务内写入一条待上行操作。
//
// 必须传业务事务的 tx：本函数失败时业务写要一起回滚，否则会出现
// "本地改了、中心永远不知道"的不一致。重复入队（同 op_key）静默忽略，
// 保证重放/重试不会堆积第二条。
func Enqueue(tx *gorm.DB, edgeID, eventType, bizKey string, bizRev int64, payload any) error {
	raw, err := encodePayload(payload)
	if err != nil {
		return err
	}
	now := time.Now()
	op := Op{
		OpKey:         OpKey(edgeID, eventType, bizKey, bizRev),
		EventType:     eventType,
		BizKey:        bizKey,
		BizRev:        bizRev,
		Payload:       raw,
		Status:        StatusPending,
		NextAttemptAt: now,
		CreatedAt:     now,
	}
	// DoNothing：同一业务事实重复入队视为已存在。
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "op_key"}},
		DoNothing: true,
	}).Create(&op).Error
}
