// Package pickingcode 生成拣选单业务编码。
//
// 拣选单原来只有自增 id：边端开工/完成的事实要上行到中心，
// 但两端 id 不同域，传 id 只会改到别的单上。编码是两端唯一的业务键：
// 边端（或中心）在建单时生成，开工/完成只带编码，中心按它幂等落库。
//
// 格式：JK-{来源}-{yyMMdd}-{日内序号}
//
//	来源是边端 edge.id（如 edge-winding-01）或中心的固定来源 "center"。
//	没有来源前缀，多台边端同一天各出第 1 张单就会撞同一个编码。
//
// 与 packingcode 同一套规则：边端断网时也要能出单，
// 编码必须在本地算出来，格式则必须与中心补码完全一致。
package pickingcode

import (
	"fmt"
	"strings"
	"time"

	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
)

// MaxLen 对齐 picking_orders.code 的 VARCHAR(64)。
const MaxLen = 64

// CenterSource 是中心补码时使用的来源段。
const CenterSource = "center"

// 日内序号宽度，与 packingcode 的习惯一致。
const seqWidth = 4

// Build 拼出拣选单编码。source 是边端 edge.id 或 CenterSource；seq 从 1 开始。
//
// 序号超过四位时按实际位数扩展而不截断——宁可编码变长，
// 也不能让同一天两张单拿到同一个编码。
func Build(source string, date time.Time, seq int) (string, error) {
	prefix, err := Prefix(source, date)
	if err != nil {
		return "", err
	}
	if seq <= 0 {
		return "", fmt.Errorf("拣选单日内序号必须从 1 开始，当前 %d", seq)
	}
	code := fmt.Sprintf("%s-%0*d", prefix, seqWidth, seq)
	if len(code) > MaxLen {
		return "", fmt.Errorf("拣选单编码长度 %d 超过上限 %d", len(code), MaxLen)
	}
	return code, nil
}

// Prefix 返回不含日内序号的编码前缀，数据库按它统计当天已用序号。
func Prefix(source string, date time.Time) (string, error) {
	src := strings.TrimSpace(source)
	if src == "" {
		return "", fmt.Errorf("拣选单编码缺少来源（edge.id 为空？）")
	}
	if strings.ContainsAny(src, "|\t\r\n ") {
		return "", fmt.Errorf("拣选单编码来源 %q 含非法字符", source)
	}
	if date.IsZero() {
		return "", fmt.Errorf("拣选单编码缺少业务日期")
	}
	prefix := "JK-" + src + "-" + date.Format("060102")
	if len(prefix) >= MaxLen {
		return "", fmt.Errorf("拣选单编码前缀长度 %d 已接近上限 %d", len(prefix), MaxLen)
	}
	return prefix, nil
}

// Next 在给定库内生成一个当前未被占用的编码。
//
// 先按前缀统计当天已用条数作为起点，再逐号确认未占用：
// 单纯按 count+1 会在删除/并发写入时撞唯一索引。
// 最终兜底仍是 picking_orders.code 的唯一索引。
func Next(db *gorm.DB, source string, now time.Time) (string, error) {
	prefix, err := Prefix(source, now)
	if err != nil {
		return "", err
	}

	var used int64
	if err := db.Model(&model.PickingOrder{}).
		Where(`code LIKE ? ESCAPE '\'`, likePrefix(prefix)).
		Count(&used).Error; err != nil {
		return "", err
	}

	for seq := int(used) + 1; seq <= int(used)+1000; seq++ {
		code, err := Build(source, now, seq)
		if err != nil {
			return "", err
		}
		var taken int64
		if err := db.Model(&model.PickingOrder{}).Where("code = ?", code).Count(&taken).Error; err != nil {
			return "", err
		}
		if taken == 0 {
			return code, nil
		}
	}
	return "", fmt.Errorf("拣选单日内序号空间耗尽: %s", prefix)
}

// likePrefix 把前缀转成 LIKE 模式，并转义通配符。
func likePrefix(prefix string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(prefix) + "%"
}
