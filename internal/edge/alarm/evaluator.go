// Package alarm 把现场配置里的告警规则落到点表读数上。
//
// 为什么单独成包而不是塞进各插件的 OnPLCEvent：
// 告警规则是现场配置的一部分，与工位业务（落筒/拣选/打包）无关。
// 四个插件共享同一套求值逻辑，放在这里才能保证"同一份配置在哪个工位
// 都按同样的语义告警"，也方便脱离 PLC 单独测试。
package alarm

import (
	"fmt"
	"sync"

	"github.com/igh-platform/igh-platform/internal/shared/protocol"
	"github.com/igh-platform/igh-platform/internal/shared/siteconfig"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

// Evaluator 按最后一次读数判断每条规则的"正常/异常"并产生边沿事件。
//
// 只在状态翻转时上报：每个轮询周期都把异常重复报一次，中心会堆满
// 同一条告警；而完全不上报又会让"恢复"丢失。状态缓存在内存里，
// 边端重启后的首条读数若仍是异常会再报一次，中心对同 (code, device)
// 的未解决告警做复用，不会因此多出一行。
type Evaluator struct {
	mu    sync.Mutex
	rules []siteconfig.AlarmRule
	// active 记录每条规则当前是否处于异常态，键为 device + "\x00" + code
	active map[string]bool
}

func NewEvaluator(rules []siteconfig.AlarmRule) *Evaluator {
	e := &Evaluator{active: make(map[string]bool)}
	e.SetRules(rules)
	return e
}

// SetRules 整体替换规则（配置生效时调用）。
//
// 已删除的规则同时清掉状态：同一条规则先删后加时，
// 残留的"异常中"会让边端以为恢复事件已经报过，之后不再上报。
func (e *Evaluator) SetRules(rules []siteconfig.AlarmRule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules = append([]siteconfig.AlarmRule(nil), rules...)

	keep := make(map[string]bool, len(rules))
	for _, r := range rules {
		keep[ruleKey(r.Device, r.Code)] = true
	}
	for k := range e.active {
		if !keep[k] {
			delete(e.active, k)
		}
	}
}

// Evaluate 用一次点表快照求值，返回本次需要上行的事件。
//
// data 是 PLC 管理器上报的 plc_points 负载，values 是本次读到的整组快照。
// 规则点位不在本次快照里（属于其他分组）时跳过：那次读数自然会看到它。
func (e *Evaluator) Evaluate(deviceCode string, data map[string]any) []types.EdgeEvent {
	if et, _ := data["event_type"].(string); et != "plc_points" {
		return nil
	}
	values, _ := data["values"].(map[string]any)
	if len(values) == 0 {
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	var events []types.EdgeEvent
	for _, r := range e.rules {
		if r.Device != deviceCode {
			continue
		}
		v, ok := values[r.Point]
		if !ok {
			continue
		}
		abnormal := truthy(v)
		key := ruleKey(r.Device, r.Code)
		if e.active[key] == abnormal {
			continue
		}
		e.active[key] = abnormal

		if abnormal {
			events = append(events, types.EdgeEvent{
				EventType: protocol.EventAlarm,
				Payload: map[string]any{
					"device_code": r.Device,
					"alarm_code":  r.Code,
					"level":       levelOrDefault(r.Level),
					"message":     messageOrDefault(r, v),
					"suggestion":  r.Suggestion,
					"point":       r.Point,
					"value":       v,
				},
			})
			continue
		}
		events = append(events, types.EdgeEvent{
			EventType: protocol.EventAlarmResolved,
			Payload: map[string]any{
				"device_code": r.Device,
				"alarm_code":  r.Code,
				"point":       r.Point,
			},
		})
	}
	return events
}

func ruleKey(device, code string) string { return device + "\x00" + code }

// truthy 定义"异常"：bool 为 true、数值非 0、字符串非空。
// 点表从 PLC 读出的数值类型由 DecodeValue 决定，这里是进程内值，不必走 JSON。
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int8:
		return x != 0
	case int16:
		return x != 0
	case int32:
		return x != 0
	case int64:
		return x != 0
	case uint:
		return x != 0
	case uint8:
		return x != 0
	case uint16:
		return x != 0
	case uint32:
		return x != 0
	case uint64:
		return x != 0
	case float32:
		return x != 0
	case float64:
		return x != 0
	default:
		return false
	}
}

func levelOrDefault(level string) string {
	if level == "" {
		return "normal"
	}
	return level
}

func messageOrDefault(r siteconfig.AlarmRule, v any) string {
	if r.Message != "" {
		return r.Message
	}
	return fmt.Sprintf("%s: %v", r.Point, v)
}
