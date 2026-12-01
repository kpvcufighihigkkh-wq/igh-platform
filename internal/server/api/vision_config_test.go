package api

import (
	"testing"

	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/shared/config"
)

// 路由必须把项目配置里的 vision 段传下去：旧实现固定传空配置，
// /vision/inspect 在任何配置下都返回 disabled，现场配了设备也启用不了。
func TestVisionConfig_FromProjectConfig(t *testing.T) {
	on := &config.ProjectConfig{Vision: config.Vision{
		Enabled:    true,
		Endpoint:   "http://192.168.2.50:9000",
		TimeoutSec: 8,
	}}
	if svc := service.NewVisionService(visionConfig(on)); !svc.IsEnabled() {
		t.Fatal("vision.enabled=true 且 endpoint 非空时应启用")
	}

	off := &config.ProjectConfig{}
	if service.NewVisionService(visionConfig(off)).IsEnabled() {
		t.Fatal("缺省配置不应启用外检")
	}

	// endpoint 为空时即使 enabled=true 也不能启用，否则请求会打到空地址。
	half := &config.ProjectConfig{Vision: config.Vision{Enabled: true}}
	if service.NewVisionService(visionConfig(half)).IsEnabled() {
		t.Fatal("endpoint 为空时不应启用")
	}
}
