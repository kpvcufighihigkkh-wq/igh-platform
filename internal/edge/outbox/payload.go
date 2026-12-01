package outbox

import "encoding/json"

// encodePayload 把业务快照序列化为入库文本。
//
// 直接存文本而不是结构体：不同类型的 payload 字段差异很大，
// 传输层只负责搬运，解析交给中心的 EdgeOpService。
func encodePayload(v any) (string, error) {
	if v == nil {
		return "null", nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
