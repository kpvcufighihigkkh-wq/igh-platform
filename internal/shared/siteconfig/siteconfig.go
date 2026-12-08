// Package siteconfig 定义"现场配置"——那些必须由现场人员按实际机械布局填写、
// 不能写死在代码或仓库里的数据。
//
// 包含三类：
//  1. PLC 点表   ：DB 号、块偏移、机位步长、字段字节布局
//  2. 装载位置查表：卷绕机锭位 + 落筒侧 → 容器位置
//  3. 外检锭位映射：打标头 + 段序 → 模块内锭位
//
// 设计约束：
//   - 同一份文档同时可在中心编辑、随心跳下发、在边端落盘缓存，
//     因此只依赖 JSON，不绑定任何存储格式
//   - 校验与构造完全分离于加载：中心保存前校验一次，边端应用前再校验一次
//   - 版本单调递增；边端只在人工确认后才把新版本切换为生效版本
package siteconfig

import (
	"fmt"

	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/geometry"
)

// Document 是一份完整的现场配置。
//
// 三个部分相互独立，可以只更新其中之一：
// 未填写的部分表示"该边端不使用这类配置"，不是"清空"。
type Document struct {
	// Version 是中心侧的单调递增版本号，用于边端判断是否需要更新
	Version int `json:"version"`
	// UpdatedAt 是最后一次保存时间（RFC3339），仅用于展示与排查
	UpdatedAt string `json:"updated_at,omitempty"`
	// UpdatedBy 是最后修改人，便于追溯是谁改了现场配置
	UpdatedBy string `json:"updated_by,omitempty"`
	// Remark 是本次修改说明，回滚时能看懂每一版为什么改
	Remark string `json:"remark,omitempty"`

	// PLC 是要下发给边端的 PLC 设备点表（按 code 覆盖同名设备）
	PLC []config.PLCDevice `json:"plc,omitempty"`
	// Loading 是装载位置查表
	Loading *geometry.LoadingDoc `json:"loading,omitempty"`
	// Heads 是外检锭位映射
	Heads *geometry.HeadMapsDoc `json:"heads,omitempty"`
	// Pallets 是包装栈板垛型。每层位置数可不同（底层满排、上层收窄），
	// 因为不同产品/包装机的垛型不一样，而 PLC 只给得出总层数。
	Pallets *geometry.PalletLayoutsDoc `json:"pallets,omitempty"`
	// Alarms 是点表驱动的告警规则。
	Alarms []AlarmRule `json:"alarms,omitempty"`
}

// AlarmRule 声明"点位的哪种取值算异常"。
//
// 边端每次读到 Point 所在分组时比较该点的值：由正常变异常产生一条 alarm
// 事件，由异常恢复为正常产生 alarm_resolved。中心按 (code, device) 定位
// 告警记录，因此同一设备内 Code 不能重复。
//
// Point 用展开后的点地址键（与边端 /edge/plc/values 的键一致）：
//
//	无锭位：       status/Alarm
//	单面锭位：     winder_data/W1/Alarm
//	双胞胎两侧：   winder_data/W1/left/Alarm
//
// 值语义：bool 的 true、数值非 0、字符串非空都算"异常"。
type AlarmRule struct {
	// Device 是 PLC 设备编码（对应 PLCDevice.Code）
	Device string `json:"device"`
	// Point 是展开后的点地址键
	Point string `json:"point"`
	// Code 是告警编码，边端与中心都靠它关联告警与恢复
	Code string `json:"code"`
	// Level 为 urgent / important / normal，留空按 normal
	Level string `json:"level,omitempty"`
	// Message 是告警文案，留空则用点位与取值拼一条
	Message string `json:"message,omitempty"`
	// Suggestion 是处理建议，可留空
	Suggestion string `json:"suggestion,omitempty"`
}

// Validate 校验整份文档，返回全部问题而不是遇到第一个就返回。
//
// 为什么收集全部问题：现场人员在页面上一次就能看到所有错误，
// 比"改一条、保存、再报下一条"高效得多。
func Validate(doc *Document) []string {
	if doc == nil {
		return []string{"配置文档为空"}
	}
	var problems []string

	seen := make(map[string]int, len(doc.PLC))
	for i := range doc.PLC {
		d := &doc.PLC[i]
		if prev, dup := seen[d.Code]; dup {
			problems = append(problems, fmt.Sprintf(
				"PLC 设备 %q 重复出现（第 %d 条与第 %d 条）", d.Code, prev+1, i+1))
			continue
		}
		seen[d.Code] = i
		if err := config.ValidatePLCDevice(d); err != nil {
			problems = append(problems, fmt.Sprintf("PLC 设备 %q：%v", d.Code, err))
		}
	}

	if doc.Loading != nil {
		if _, err := geometry.BuildLoadingSequences(doc.Loading, "装载位置查表"); err != nil {
			problems = append(problems, err.Error())
		}
	}

	if doc.Heads != nil {
		if _, err := geometry.BuildHeadMaps(doc.Heads, "外检锭位映射"); err != nil {
			problems = append(problems, err.Error())
		}
	}

	if doc.Pallets != nil {
		if _, err := geometry.BuildPalletLayouts(doc.Pallets, "包装栈板垛型"); err != nil {
			problems = append(problems, err.Error())
		}
	}

	problems = append(problems, validateAlarms(doc)...)

	return problems
}

// alarmLevels 是异常管理页面认的级别。留空按 normal 处理，
// 写错级别的告警在页面上会被当成"一般"显示，现场会误判严重程度。
var alarmLevels = map[string]bool{"urgent": true, "important": true, "normal": true}

// validateAlarms 校验告警规则。
//
// 每条规则必须指到一个真实存在的展开点位：写成 /edge/plc/values 里没出现过的
// 键，边端永远匹配不到，现场看到的只是"配了规则却不告警"，排查成本很高。
func validateAlarms(doc *Document) []string {
	if len(doc.Alarms) == 0 {
		return nil
	}
	// 设备 → 该设备展开后的点地址键集合
	devicePoints := make(map[string]map[string]bool, len(doc.PLC))
	for i := range doc.PLC {
		points := make(map[string]bool)
		for _, p := range config.ExpandPoints(&doc.PLC[i]) {
			points[p.Key()] = true
		}
		devicePoints[doc.PLC[i].Code] = points
	}

	var problems []string
	// 同一设备内的告警编码必须唯一：中心按 (code, device) 关联告警与恢复
	seen := make(map[string]map[string]int, len(doc.PLC))
	for i, r := range doc.Alarms {
		at := fmt.Sprintf("告警规则 #%d", i+1)
		if r.Device == "" {
			problems = append(problems, at+"：未选择 PLC 设备")
			continue
		}
		points, ok := devicePoints[r.Device]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s：设备 %q 不在点表里", at, r.Device))
			continue
		}
		if r.Point == "" {
			problems = append(problems, at+"：未指定点位")
		} else if !points[r.Point] {
			problems = append(problems, fmt.Sprintf(
				"%s：点位 %q 不存在于设备 %q（请从点表字段中选择）", at, r.Point, r.Device))
		}
		if r.Code == "" {
			problems = append(problems, at+"：告警编码不能为空")
		} else if len(r.Code) > alarmCodeMaxLen {
			problems = append(problems, fmt.Sprintf(
				"%s：告警编码 %q 过长（最多 %d 个字符）", at, r.Code, alarmCodeMaxLen))
		}
		if r.Level != "" && !alarmLevels[r.Level] {
			problems = append(problems, fmt.Sprintf(
				"%s：级别 %q 无效，只能是 urgent / important / normal", at, r.Level))
		}
		if r.Code != "" {
			if seen[r.Device] == nil {
				seen[r.Device] = make(map[string]int)
			}
			if prev, dup := seen[r.Device][r.Code]; dup {
				problems = append(problems, fmt.Sprintf(
					"%s：设备 %q 内告警编码 %q 重复（第 %d 条与第 %d 条）",
					at, r.Device, r.Code, prev+1, i+1))
			} else {
				seen[r.Device][r.Code] = i
			}
		}
	}
	return problems
}

// alarmCodeMaxLen 与中心 Alarm.AlarmCode 列宽一致。
const alarmCodeMaxLen = 32

// BuildPLCDevices 校验并返回 PLC 设备列表。
//
// 返回拷贝，避免调用方修改内部状态后影响已下发的配置。
func BuildPLCDevices(doc *Document) ([]config.PLCDevice, error) {
	if doc == nil || len(doc.PLC) == 0 {
		return nil, nil
	}
	out := make([]config.PLCDevice, len(doc.PLC))
	copy(out, doc.PLC)
	for i := range out {
		if err := config.ValidatePLCDevice(&out[i]); err != nil {
			return nil, fmt.Errorf("PLC 设备 %q：%w", out[i].Code, err)
		}
	}
	return out, nil
}
