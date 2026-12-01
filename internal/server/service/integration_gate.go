package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// StartupGateInput 是启动时必须一并检查的配置组合。
//
// 这些组合单独看都"只是配置"，合在一起才会产生静默的数据错误：
// 例如归档硬删 + 游标增量会让客户永久漏掉被删的那一批。
type StartupGateInput struct {
	IntegrationEnabled bool
	ERPMode            string
	ArchiveEnabled     bool
	ArchiveDryRun      bool
	// LegacyPushEnv 是 IGH_LEGACY_ERP_PUSH 的值（"1" 表示显式放行）。
	LegacyPushEnv string
}

// ValidateStartupGates 校验本批方案要求的互斥关系。
//
// 为什么必须在启动时失败而不是运行时告警：
// 配错的后果是"数据悄悄少了一段"或"两套通道同时写"，这两种问题
// 都不会在日志里主动喊出来，只有拒绝启动才能逼现场把配置改对。
func ValidateStartupGates(in StartupGateInput) error {
	// 1) 旧的推送通道（push_only / bidirectional）默认禁止：
	//    两条路径本质上都是"我们写别人的系统"，与本批"客户来拉"的方向相反。
	//    push_only 需要直连客户库，bidirectional 的 pull 从未实现，
	//    保留它们只会让现场误以为还需要维护写库凭据。
	if in.ERPMode != "" && in.ERPMode != ModeDisabled && in.LegacyPushEnv != "1" {
		return fmt.Errorf("ERP %s 推送模式已废弃且默认禁止：确需临时回滚请显式设置 %s=1；"+
			"新方案应使用只读集成 API（integration.enabled=true）", in.ERPMode, LegacyPushEnvVar)
	}

	// 2) 对外拉取与旧推送互斥：同一批数据不应同时"被客户拉"和"我们写客户库"。
	if in.IntegrationEnabled && in.ERPMode != "" && in.ERPMode != ModeDisabled {
		return fmt.Errorf("integration.enabled=true 与 ERP 推送模式（%s）互斥：push 已废弃，只保留拉取 API", in.ERPMode)
	}

	// 3) 归档硬删会让游标增量永久漏数据：
	//    客户已翻过的水位不会回头，被删的 doffings/bobbins 再也拉不到。
	//    dry_run 不删数据，可以共存。
	if in.IntegrationEnabled && in.ArchiveEnabled && !in.ArchiveDryRun {
		return fmt.Errorf("integration.enabled=true 与 archive.enabled=true（非 dry_run）互斥：" +
			"归档会硬删 doffings/bobbins，导致游标增量漏数据；请先开 archive.dry_run 或关闭集成")
	}
	return nil
}

// HashIntegrationKey 计算对外 API key 的存储摘要。
// 只用于生成配置与测试；服务端校验时用常量时间比较。
func HashIntegrationKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// IsSHA256Hex 判断字符串是否是 64 位 SHA-256 十六进制摘要。
func IsSHA256Hex(s string) bool {
	raw, err := hex.DecodeString(strings.TrimSpace(s))
	return err == nil && len(raw) == 32
}
