package alarm

import (
	"testing"

	"github.com/igh-platform/igh-platform/internal/shared/protocol"
	"github.com/igh-platform/igh-platform/internal/shared/siteconfig"
)

func pointsEvent(values map[string]any) map[string]any {
	return map[string]any{
		"event_type": "plc_points",
		"changed":    values,
		"values":     values,
	}
}

func TestEvaluator_AlarmAndResolve(t *testing.T) {
	e := NewEvaluator([]siteconfig.AlarmRule{
		{Device: "winder-L01", Point: "status/Alarm", Code: "ALM-01", Level: "urgent", Message: "卡丝"},
	})

	// 首次读到异常：产生一条 alarm
	events := e.Evaluate("winder-L01", pointsEvent(map[string]any{"status/Alarm": true}))
	if len(events) != 1 || events[0].EventType != protocol.EventAlarm {
		t.Fatalf("want one alarm event, got %+v", events)
	}
	p := events[0].Payload
	if p["alarm_code"] != "ALM-01" || p["device_code"] != "winder-L01" ||
		p["level"] != "urgent" || p["message"] != "卡丝" {
		t.Fatalf("payload = %+v", p)
	}

	// 持续异常：不能每个轮询周期都重复上报
	if events := e.Evaluate("winder-L01", pointsEvent(map[string]any{"status/Alarm": true})); len(events) != 0 {
		t.Fatalf("持续异常不应重复上报，got %+v", events)
	}

	// 恢复：产生 alarm_resolved
	events = e.Evaluate("winder-L01", pointsEvent(map[string]any{"status/Alarm": false}))
	if len(events) != 1 || events[0].EventType != protocol.EventAlarmResolved {
		t.Fatalf("want one resolved event, got %+v", events)
	}
	if events[0].Payload["alarm_code"] != "ALM-01" || events[0].Payload["device_code"] != "winder-L01" {
		t.Fatalf("payload = %+v", events[0].Payload)
	}

	// 已恢复再读到正常：静默
	if events := e.Evaluate("winder-L01", pointsEvent(map[string]any{"status/Alarm": false})); len(events) != 0 {
		t.Fatalf("恢复后不应再上报，got %+v", events)
	}
}

func TestEvaluator_IgnoresOtherDevicesAndGroups(t *testing.T) {
	e := NewEvaluator([]siteconfig.AlarmRule{
		{Device: "winder-L01", Point: "status/Alarm", Code: "ALM-01"},
	})

	// 其他设备的读数不参与本规则
	if events := e.Evaluate("winder-L02", pointsEvent(map[string]any{"status/Alarm": true})); len(events) != 0 {
		t.Fatalf("其他设备不应触发，got %+v", events)
	}
	// 本次快照没有该点位（属于别的分组）：跳过，等那次读数
	if events := e.Evaluate("winder-L01", pointsEvent(map[string]any{"winder_data/W1/Alarm": true})); len(events) != 0 {
		t.Fatalf("快照缺少点位时不应触发，got %+v", events)
	}
	// 非点表事件不参与
	if events := e.Evaluate("winder-L01", map[string]any{"event_type": "plc_data", "data": []byte{1}}); len(events) != 0 {
		t.Fatalf("非点表事件不应触发，got %+v", events)
	}
}

func TestEvaluator_DefaultLevelAndMessage(t *testing.T) {
	e := NewEvaluator([]siteconfig.AlarmRule{
		{Device: "d1", Point: "p/x", Code: "C1"},
	})
	events := e.Evaluate("d1", pointsEvent(map[string]any{"p/x": int16(5)}))
	if len(events) != 1 {
		t.Fatalf("want one event, got %+v", events)
	}
	if events[0].Payload["level"] != "normal" {
		t.Fatalf("empty level should default to normal, got %v", events[0].Payload["level"])
	}
	if msg, _ := events[0].Payload["message"].(string); msg == "" {
		t.Fatal("message should not be empty")
	}
}

// 规则先删后加时，残留的"异常中"会让恢复事件永远不再上报。
func TestEvaluator_SetRulesResetsRemovedState(t *testing.T) {
	rule := siteconfig.AlarmRule{Device: "d1", Point: "p/x", Code: "C1"}
	e := NewEvaluator([]siteconfig.AlarmRule{rule})
	if events := e.Evaluate("d1", pointsEvent(map[string]any{"p/x": true})); len(events) != 1 {
		t.Fatalf("first alarm missing: %+v", events)
	}

	e.SetRules(nil)
	e.SetRules([]siteconfig.AlarmRule{rule})

	// 重新加入规则后，仍然异常应当重新报一次
	if events := e.Evaluate("d1", pointsEvent(map[string]any{"p/x": true})); len(events) != 1 {
		t.Fatalf("rule re-added should raise again, got %+v", events)
	}
}
