// Package packingcode 生成包装单业务编码。
//
// 包装单原来只有自增 id，跨端（边端建单 / 中心落库）对不上号。
// 编码是两端唯一的业务键：边端在本地事务里生成并随 outbox 上行，
// 中心只按编码幂等 upsert，绝不传自增 id。
//
// 格式：PK-{来源}-{yyMMdd}-{日内序号}
//
//	来源是边端 edge.id（如 edge-winding-01）或中心的固定来源 "center"。
//	加来源前缀不是好看：多台边端可能同一天各出第 1 张单，
//	没有前缀就会撞同一个编码，中心把两张不同的单当成一张。
//
// 放在 shared 而不是各端各写一份：边端断网时仍要能出单，
// 编码必须在边端本地算出来，格式则必须与中心补码完全一致。
package packingcode

import (
	"fmt"
	"strings"
	"time"

	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
)

// MaxLen 对齐 packing_orders.code 的 VARCHAR(64)。
const MaxLen = 64

// CenterSource 是中心补码时使用的来源段。
// 与边端 edge.id 分开，避免与某个边端同名造成编码空间重叠。
const CenterSource = "center"

// 日内序号宽度，与 palletcode 的日均序号习惯一致。
const seqWidth = 4

// Build 拼出包装单编码。
//
// source 是边端 edge.id 或 CenterSource；seq 从 1 开始。
// 序号超过四位时按实际位数扩展而不截断——宁可编码变长，
// 也不能让同一天两张单拿到同一个编码。
func Build(source string, date time.Time, seq int) (string, error) {
	prefix, err := Prefix(source, date)
	if err != nil {
		return "", err
	}
	if seq <= 0 {
		return "", fmt.Errorf("包装单日内序号必须从 1 开始，当前 %d", seq)
	}
	code := fmt.Sprintf("%s-%0*d", prefix, seqWidth, seq)
	if len(code) > MaxLen {
		return "", fmt.Errorf("包装单编码长度 %d 超过上限 %d", len(code), MaxLen)
	}
	return code, nil
}

// Prefix 返回不含日内序号的编码前缀，数据库按它统计当天已用序号。
//
// source 里出现 "|" 或空白会破坏 op_key 的可读性与日志排查，
// 宁可在建单前直接拒绝，也不要生成一个事后难查的键。
func Prefix(source string, date time.Time) (string, error) {
	src := strings.TrimSpace(source)
	if src == "" {
		return "", fmt.Errorf("包装单编码缺少来源（edge.id 为空？）")
	}
	if strings.ContainsAny(src, "|\t\r\n ") {
		return "", fmt.Errorf("包装单编码来源 %q 含非法字符", source)
	}
	if date.IsZero() {
		return "", fmt.Errorf("包装单编码缺少业务日期")
	}
	prefix := "PK-" + src + "-" + date.Format("060102")
	if len(prefix) >= MaxLen {
		return "", fmt.Errorf("包装单编码前缀长度 %d 已接近上限 %d", len(prefix), MaxLen)
	}
	return prefix, nil
}

// Next 在给定库内生成一个当前未被占用的编码。
//
// 先按前缀统计当天已用条数作为起点，再逐号确认未占用：
// 编码可能被删除或由另一进程先写入，单纯按 count+1 会撞唯一索引。
// 并发下的最终兜底仍是 packing_orders.code 的唯一索引，
// 调用方应把唯一冲突转成 409 而不是 500。
func Next(db *gorm.DB, source string, now time.Time) (string, error) {
	prefix, err := Prefix(source, now)
	if err != nil {
		return "", err
	}

	var used int64
	if err := db.Model(&model.PackingOrder{}).
		Where(`code LIKE ? ESCAPE '\'`, likePrefix(prefix)).
		Count(&used).Error; err != nil {
		return "", err
	}

	// 从已用条数起步能避免每次从 1 开始逐条探测；
	// 上限留出足够余量，找不到空位说明前缀配置有问题。
	for seq := int(used) + 1; seq <= int(used)+1000; seq++ {
		code, err := Build(source, now, seq)
		if err != nil {
			return "", err
		}
		var taken int64
		if err := db.Model(&model.PackingOrder{}).Where("code = ?", code).Count(&taken).Error; err != nil {
			return "", err
		}
		if taken == 0 {
			return code, nil
		}
	}
	return "", fmt.Errorf("包装单日内序号空间耗尽: %s", prefix)
}

// likePrefix 把前缀转成 LIKE 模式，并转义通配符。
// 来源里允许下划线（edge_01 这类命名），不能让 "_" 被当成通配符。
func likePrefix(prefix string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(prefix) + "%"
}
