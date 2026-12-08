package siteconfig

import (
	"strings"
	"testing"

	"github.com/igh-platform/igh-platform/internal/shared/config"
)

// alarmTestDoc 构造一份含点表的最小文档：
//   - status/Alarm        无锭位
//   - winder_data/W1/left/Alarm 双胞胎一侧
func alarmTestDoc() *Document {
	return &Document{
		PLC: []config.PLCDevice{{
			Code: "winder-L01",
			Host: "10.0.0.10",
			Port: 102,
			PollGroups: []config.PLCPollGroup{
				{
					Name: "status", DB: 1, Start: 0, Length: 2,
					Points: []config.PLCPoint{{Name: "Alarm", Offset: 0, Type: "bool", Bit: 0}},
				},
				{
					Name: "winder_data", DB: 2, Start: 0, Length: 4,
					Repeat: &config.PLCRepeat{
						Count: 1, Stride: 4,
						Sides: &config.PLCUdtSide{
							Left:  config.PLCSideOffset{Offset: 0},
							Right: config.PLCSideOffset{Offset: 2},
						},
					},
					Points: []config.PLCPoint{{Name: "Alarm", Offset: 0, Type: "bool", Bit: 0}},
				},
			},
		}},
	}
}

func TestValidateAlarms(t *testing.T) {
	tests := []struct {
		name   string
		rule   AlarmRule
		wantIn string // 期望的错误片段；空表示应当通过
	}{
		{
			name: "无锭位点位通过",
			rule: AlarmRule{Device: "winder-L01", Point: "status/Alarm", Code: "ALM-01"},
		},
		{
			name: "双胞胎点位通过",
			rule: AlarmRule{Device: "winder-L01", Point: "winder_data/W1/left/Alarm", Code: "ALM-01", Level: "urgent"},
		},
		{
			name: "设备不存在",
			rule: AlarmRule{Device: "winder-X", Point: "status/Alarm", Code: "ALM-01"},
			wantIn: "不在点表里",
		},
		{
			name: "未选设备",
			rule: AlarmRule{Point: "status/Alarm", Code: "ALM-01"},
			wantIn: "未选择 PLC 设备",
		},
		{
			name: "点位不存在",
			rule: AlarmRule{Device: "winder-L01", Point: "status/NoSuch", Code: "ALM-01"},
			wantIn: "不存在于设备",
		},
		{
			name: "未指定点位",
			rule: AlarmRule{Device: "winder-L01", Code: "ALM-01"},
			wantIn: "未指定点位",
		},
		{
			name: "编码为空",
			rule: AlarmRule{Device: "winder-L01", Point: "status/Alarm"},
			wantIn: "告警编码不能为空",
		},
		{
			name: "编码过长",
			rule: AlarmRule{Device: "winder-L01", Point: "status/Alarm", Code: strings.Repeat("A", 33)},
			wantIn: "过长",
		},
		{
			name: "级别无效",
			rule: AlarmRule{Device: "winder-L01", Point: "status/Alarm", Code: "ALM-01", Level: "warning"},
			wantIn: "级别",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := alarmTestDoc()
			doc.Alarms = []AlarmRule{tt.rule}
			problems := Validate(doc)
			if tt.wantIn == "" {
				if len(problems) > 0 {
					t.Fatalf("应当通过，却报错：%v", problems)
				}
				return
			}
			for _, p := range problems {
				if strings.Contains(p, tt.wantIn) {
					return
				}
			}
			t.Fatalf("未找到期望错误 %q，实际：%v", tt.wantIn, problems)
		})
	}
}

// 同一设备内编码重复会让中心把两条规则算成同一条告警，
// 恢复其中一条就会把另一条也消掉。必须拒绝。
func TestValidateAlarms_DuplicateCodePerDevice(t *testing.T) {
	doc := alarmTestDoc()
	doc.Alarms = []AlarmRule{
		{Device: "winder-L01", Point: "status/Alarm", Code: "ALM-01"},
		{Device: "winder-L01", Point: "winder_data/W1/left/Alarm", Code: "ALM-01"},
	}
	problems := Validate(doc)
	found := false
	for _, p := range problems {
		if strings.Contains(p, "重复") {
			found = true
		}
	}
	if !found {
		t.Fatalf("应当报编码重复，实际：%v", problems)
	}
}

// 不同设备可以复用同一个编码：中心按 (code, device) 关联。
func TestValidateAlarms_CodeReusableAcrossDevices(t *testing.T) {
	doc := alarmTestDoc()
	second := doc.PLC[0]
	second.Code = "winder-L02"
	doc.PLC = append(doc.PLC, second)
	doc.Alarms = []AlarmRule{
		{Device: "winder-L01", Point: "status/Alarm", Code: "ALM-01"},
		{Device: "winder-L02", Point: "status/Alarm", Code: "ALM-01"},
	}
	if problems := Validate(doc); len(problems) > 0 {
		t.Fatalf("跨设备同编码应当通过，实际：%v", problems)
	}
}
