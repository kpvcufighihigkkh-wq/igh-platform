package service

import (
	"strings"
	"testing"
)

// TestValidateStartupGates 覆盖验收点 5：
// push_only 未显式放行 → 失败；integration 与 archive(非 dry_run) 并存 → 失败。
func TestValidateStartupGates(t *testing.T) {
	cases := []struct {
		name string
		in   StartupGateInput
		want string // 期望错误里包含的关键字；空串表示应通过
	}{
		{
			name: "push_only 默认拒绝",
			in: StartupGateInput{
				ERPMode: ModePushOnly,
			},
			want: "IGH_LEGACY_ERP_PUSH",
		},
		{
			name: "push_only 显式放行",
			in: StartupGateInput{
				ERPMode:       ModePushOnly,
				LegacyPushEnv: "1",
			},
		},
		{
			name: "bidirectional 推送同样默认拒绝",
			in: StartupGateInput{
				ERPMode: ModeBidirectional,
			},
			want: "IGH_LEGACY_ERP_PUSH",
		},
		{
			name: "integration 与 push_only 互斥",
			in: StartupGateInput{
				IntegrationEnabled: true,
				ERPMode:            ModePushOnly,
				LegacyPushEnv:      "1",
			},
			want: "互斥",
		},
		{
			name: "integration 与归档硬删互斥",
			in: StartupGateInput{
				IntegrationEnabled: true,
				ERPMode:            ModeDisabled,
				ArchiveEnabled:     true,
				ArchiveDryRun:      false,
			},
			want: "归档",
		},
		{
			name: "integration 与归档 dry_run 可共存",
			in: StartupGateInput{
				IntegrationEnabled: true,
				ERPMode:            ModeDisabled,
				ArchiveEnabled:     true,
				ArchiveDryRun:      true,
			},
		},
		{
			name: "全 disabled 通过",
			in:   StartupGateInput{ERPMode: ModeDisabled},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateStartupGates(tc.in)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("期望通过，实际: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望失败（%s），实际通过", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误 %q 不含 %q", err.Error(), tc.want)
			}
		})
	}
}
