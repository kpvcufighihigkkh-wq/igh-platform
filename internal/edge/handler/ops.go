package handler

import (
	"encoding/json"
	"fmt"
	"time"
)

// OpUpload 是边端手工操作上行到中心的一条记录。
//
// Payload 用 json.RawMessage：它是边端事务内生成的业务快照，中心按
// event_type 自行解析；传输层不应该知道每种业务的字段。
type OpUpload struct {
	OpKey      string          `json:"op_key"`
	EventType  string          `json:"event_type"`
	BizKey     string          `json:"biz_key"`
	BizRev     int64           `json:"biz_rev"`
	OccurredAt time.Time       `json:"occurred_at"`
	Payload    json.RawMessage `json:"payload"`
}

// OpResult 是中心对单条 op 的裁决结果。
//
// Status: applied | superseded | conflict | retryable
// Retryable 为 true 表示"业务键暂时还查不到"，边端应退避重试；
// conflict 是永久性状态冲突，边端转 dead 交现场人工核对。
type OpResult struct {
	OpKey     string          `json:"op_key"`
	Status    string          `json:"status"`
	Retryable bool            `json:"retryable"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// PostOps 把一批手工操作串行提交到中心。
//
// 复用既有的多中心粘滞/换址逻辑（post）：只有网络错误或 5xx 才切换地址，
// 4xx 表示请求本身被拒，换一台中心也一样。调用方据此决定退避重试。
func (t *Transport) PostOps(edgeID string, ops []OpUpload) ([]OpResult, error) {
	result, err := t.post("/api/v1/edge/ops/batch", map[string]any{
		"edge_id": edgeID,
		"ops":     ops,
	})
	if err != nil {
		return nil, err
	}

	data, _ := result["data"].(map[string]any)
	if data == nil {
		return nil, fmt.Errorf("POST ops: 响应缺少 data")
	}
	raw, err := json.Marshal(data["results"])
	if err != nil {
		return nil, fmt.Errorf("encode ops results: %w", err)
	}
	var out []OpResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode ops results: %w", err)
	}
	return out, nil
}
