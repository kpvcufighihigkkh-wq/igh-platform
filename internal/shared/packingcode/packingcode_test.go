package packingcode

import (
	"strings"
	"testing"
	"time"
)

// 编码是包装单跨端唯一的业务键：边端建单时落库、中心按它幂等落库，
// 格式一旦变了，重传会变成"另一张单"。这里锁死格式契约。
func TestBuild_Format(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	cases := []struct {
		name   string
		source string
		seq    int
		want   string
	}{
		{"边端来源", "edge-winding-01", 1, "PK-edge-winding-01-261130-0001"},
		{"中心来源", "center", 42, "PK-center-261130-0042"},
		{"序号补零到四位", "edge-sim-01", 999, "PK-edge-sim-01-261130-0999"},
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

// 编码列是 VARCHAR(64)，超长会被中心或数据库截断/拒绝，
// 所以生成器自己必须先拒绝，不能静默截出一个可能重号的编码。
func TestBuild_LengthBound(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	got, err := Build("edge-winding-01", date, 1)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(got) > MaxLen {
		t.Errorf("编码长度 %d 超过上限 %d: %q", len(got), MaxLen, got)
	}

	// 来源占满剩余空间后必须报错，而不是截断。
	long := strings.Repeat("e", MaxLen)
	if got, err := Build(long, date, 1); err == nil {
		t.Errorf("超长来源应报错，实际得到 %q", got)
	}
}

// 空 edgeID 不能生成一个看起来正常的编码：那会让多台边端撞同一个前缀。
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
			if got, err := Build("edge-1", tc.date, tc.seq); err == nil {
				t.Errorf("期望报错，实际得到 %q", got)
			}
		})
	}
}

// 序号超过四位宽度时按实际位数扩展而不是截断：
// 宁可编码变长，也不能让同一天两张单拿到同一个编码。
func TestBuild_SequenceOverflowKeepsUnique(t *testing.T) {
	date := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)

	a, err := Build("edge-1", date, 9999)
	if err != nil {
		t.Fatalf("Build(9999): %v", err)
	}
	b, err := Build("edge-1", date, 10000)
	if err != nil {
		t.Fatalf("Build(10000): %v", err)
	}
	if a == b {
		t.Fatalf("9999 与 10000 生成了相同编码 %q", a)
	}
	if !strings.HasSuffix(b, "-10000") {
		t.Errorf("溢出的序号应完整保留，得到 %q", b)
	}
}

// 日期段取传入日期，不取"今天"：跨零点建单要跟业务日期走。
func TestBuild_UsesGivenDate(t *testing.T) {
	date := time.Date(2025, 1, 2, 0, 0, 0, 0, time.Local)
	got, err := Build("edge-1", date, 1)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !strings.Contains(got, "-250102-") {
		t.Errorf("日期段应为 250102，得到 %q", got)
	}
}
