package pickingcode

import (
	"strings"
	"testing"
	"time"
)

// 编码是拣选单跨端唯一的业务键：开工/完成上行只带编码，
// 格式一旦变了，中心会把同一条单当成另一张。这里锁死格式契约。
func TestBuild_Format(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	cases := []struct {
		name   string
		source string
		seq    int
		want   string
	}{
		{"边端来源", "edge-winding-01", 1, "JK-edge-winding-01-261130-0001"},
		{"中心来源", "center", 42, "JK-center-261130-0042"},
		{"序号补零到四位", "edge-sim-01", 999, "JK-edge-sim-01-261130-0999"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Build(tc.source, date, tc.seq)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if got != tc.want {
				t.Errorf("Build(%q, %d) = %q, want %q", tc.source, tc.seq, got, tc.want)
			}
		})
	}
}

func TestBuild_LengthBound(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	got, err := Build("edge-winding-01", date, 1)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(got) > MaxLen {
		t.Errorf("编码长度 %d 超过上限 %d: %q", len(got), MaxLen, got)
	}

	long := strings.Repeat("e", MaxLen)
	if got, err := Build(long, date, 1); err == nil {
		t.Errorf("超长来源应报错，实际得到 %q", got)
	}
}

func TestBuild_RejectsInvalidSource(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	for _, src := range []string{"", "   ", "edge|01", "edge 01"} {
		if got, err := Build(src, date, 1); err == nil {
			t.Errorf("来源 %q 应报错，实际得到 %q", src, got)
		}
	}
}

func TestBuild_RejectsInvalidInput(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	cases := []struct {
		name string
		date time.Time
		seq  int
	}{
		{"缺日期", time.Time{}, 1},
		{"序号为 0", date, 0},
		{"序号为负", date, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := Build("edge-01", tc.date, tc.seq); err == nil {
				t.Errorf("应报错，实际得到 %q", got)
			}
		})
	}
}
