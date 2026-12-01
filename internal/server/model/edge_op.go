package model

import "time"

// EdgeOp 记录边端手工业务操作（判级/称重/装车/仓库出入库）在中心的应用结果。
//
// 为什么单独建表而不是复用 edge_events：
//   - 事件通道是"PLC 事实"的至少一次投递，没有 pending/dead 语义；
//   - ops 通道是"人工操作"的可靠上行，需要按业务事实去重、需要记录
//     冲突裁决结果，还要能被现场人工核对（dead）。
//
// 唯一键 (edge_id, op_key)：
//
//	op_key 由边端按 edge|event|biz_key|biz_rev 确定性生成，
//	同一业务事实重复提交得到同一个 key，中心据此回放结果、不产生二次副作用。
//
// Status 取值：
//
//	applied    已应用业务写
//	superseded 中心版本更新（base_rev 落后），未写，边端停止重试
//	conflict   状态型冲突（库位已占/已空、栈板编码已存在），需人工核对
//	processing 事务占位（正常提交后不会停留在该状态）
type EdgeOp struct {
	ID          int64      `gorm:"primaryKey" json:"id"`
	EdgeID      string     `gorm:"size:64;not null;uniqueIndex:idx_edge_op,priority:1" json:"edge_id"`
	OpKey       string     `gorm:"size:220;not null;uniqueIndex:idx_edge_op,priority:2" json:"op_key"`
	EventType   string     `gorm:"size:32;not null;index" json:"event_type"`
	BizKey      string     `gorm:"size:220;index" json:"biz_key"`
	BizRev      int64      `json:"biz_rev"`
	Status      string     `gorm:"size:16;not null;index" json:"status"`
	ResultJSON  string     `gorm:"type:text" json:"-"`
	Error       string     `gorm:"type:text" json:"error,omitempty"`
	OccurredAt  time.Time  `json:"occurred_at"`
	ReceivedAt  time.Time  `gorm:"not null" json:"received_at"`
	ProcessedAt *time.Time `json:"processed_at,omitempty"`
}

func (EdgeOp) TableName() string { return "edge_ops" }
