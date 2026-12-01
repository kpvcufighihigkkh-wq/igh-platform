package service

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/viper"

	"github.com/igh-platform/igh-platform/internal/shared/logger"
)

// IntegrationKey 是一个 ERP 对接凭证。
//
// 只存 SHA-256 十六进制摘要，绝不存明文：配置文件会进版本库、被打进
// 排查包，也会被运维随手拷走。明文 key 只在生成那一刻由
// cmd/apikeygen 打印一次。
type IntegrationKey struct {
	Name string `mapstructure:"name" yaml:"name"`
	// KeySHA256 是 32 字节随机 key 的 SHA-256 十六进制摘要（64 字符）。
	KeySHA256 string   `mapstructure:"key_sha256" yaml:"key_sha256"`
	Scopes    []string `mapstructure:"scopes" yaml:"scopes"`
	Enabled   bool     `mapstructure:"enabled" yaml:"enabled"`
}

// IntegrationConfig 对应 configs/integration/api.yaml。
//
// 与 erp/integration.yaml 分开：那份是旧的"写客户库"配置（已废弃），
// 这份是"客户来拉数据"的只读 API 配置，两者的凭据、语义、生命周期都不同，
// 混在一个文件里迟早会被现场改串。
type IntegrationConfig struct {
	Enabled bool             `mapstructure:"enabled" yaml:"enabled"`
	Keys    []IntegrationKey `mapstructure:"keys" yaml:"keys"`
}

// LoadIntegrationConfig 从 <configDir>/integration/api.yaml 读取对外 API 配置。
//
// 读不到文件或解析失败时返回 enabled=false：对外接口是暴露面，
// 配置缺失时必须"关闭"而不是"按默认值猜着打开"。
func LoadIntegrationConfig(configDir string) IntegrationConfig {
	cfg := IntegrationConfig{}
	if configDir == "" {
		configDir = "."
	}

	v := viper.New()
	v.SetConfigName("api")
	v.SetConfigType("yaml")
	v.AddConfigPath(filepath.Join(configDir, "integration"))

	if err := v.ReadInConfig(); err != nil {
		logger.L.Infow("integration api: 未读到 api.yaml，对外接口保持关闭",
			"dir", filepath.Join(configDir, "integration"), "error", err)
		return cfg
	}
	if err := v.Unmarshal(&cfg); err != nil {
		logger.L.Errorw("integration api: api.yaml 解析失败，对外接口保持关闭", "error", err)
		return IntegrationConfig{}
	}

	// 摘要不合法（长度/字符）的 key 直接剔除：留着它只会让现场
	// 拿着"看起来配了"的 key 一直 401，却不知道是配置写错了。
	valid := make([]IntegrationKey, 0, len(cfg.Keys))
	for _, k := range cfg.Keys {
		k.KeySHA256 = strings.ToLower(strings.TrimSpace(k.KeySHA256))
		raw, err := hex.DecodeString(k.KeySHA256)
		if err != nil || len(raw) != 32 || strings.TrimSpace(k.Name) == "" {
			logger.L.Warnw("integration api: 忽略无效 key（需要 name 与 64 位 SHA-256 十六进制）", "name", k.Name)
			continue
		}
		valid = append(valid, k)
	}
	cfg.Keys = valid

	if cfg.Enabled {
		enabled := 0
		for _, k := range valid {
			if k.Enabled {
				enabled++
			}
		}
		logger.L.Infow("integration api 已启用", "keys", len(valid), "enabled_keys", enabled)
	} else {
		logger.L.Info("integration api 未启用（integration.enabled=false）")
	}
	return cfg
}

// LegacyPushEnvVar 是旧 push_only 模式的显式放行开关。
//
// 留这个开关只为现场临时回滚：正常路径已经改成客户来拉，不再写客户库。
// 不设置时 push_only 直接拒绝启动，避免"配置忘了改回 disabled"导致
// 两套通道同时写同一批数据。
const LegacyPushEnvVar = "IGH_LEGACY_ERP_PUSH"

// LegacyPushAllowed 判断旧写库模式是否被显式放行。
func LegacyPushAllowed() bool {
	return os.Getenv(LegacyPushEnvVar) == "1"
}
