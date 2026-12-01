package plc

import (
	"bytes"
	"testing"

	"github.com/igh-platform/igh-platform/internal/shared/config"
)

// TestSimulation_WriteOverlayKeepsProfile 验证写入层只覆盖显式写过的字节。
//
// 原实现的缺陷：只要客户端写过某个 DB，整个 DB 的读取都直接返回写入缓冲，
// profile 生成的值被整体遮蔽。真实 PLC 语义是"写覆盖那几个字节，
// 其它地址照常由程序刷新"，两者必须一致，否则仿真边端在握手回写后
// 会突然读不到卷绕字段。
func TestSimulation_WriteOverlayKeepsProfile(t *testing.T) {
	dev := loadFirstDevice(t)
	proto := newSimulationProtocolWithProfile(NewSimProfile(dev))
	if err := proto.Connect(); err != nil {
		t.Fatal(err)
	}
	defer proto.Disconnect()

	g := dev.PollGroups[0]
	full, err := proto.ReadArea(g.DB, g.Start, g.BlockLength())
	if err != nil {
		t.Fatal(err)
	}

	// W1 左侧 Doff_No 绝对偏移 = 0*stride + sides.left(96) + point(8) = 104。
	const doffOff = 96 + 8
	if err := proto.WriteArea(g.DB, doffOff, []byte{0x00, 0x2A}); err != nil {
		t.Fatalf("WriteArea: %v", err)
	}

	after, err := proto.ReadArea(g.DB, g.Start, g.BlockLength())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after[doffOff:doffOff+2], []byte{0x00, 0x2A}) {
		t.Fatalf("written field not preserved: got % x", after[doffOff:doffOff+2])
	}

	// 同一个 UDT 的 POSITION_Name（偏移 96..104）不应被写入层覆盖成 0。
	if !bytes.HasPrefix(after[96:104], []byte("L-01")) {
		t.Fatalf("POSITION_Name was shadowed by write layer: %q", after[96:104])
	}
	// 右侧 Doff_No（偏移 4+8=12）仍应由 profile 生成（初始为 1）。
	if bytes.Equal(after[12:14], []byte{0, 0}) {
		t.Fatalf("right side Doff_No was shadowed by write layer")
	}
	// 未写入区域应与第一次生成完全一致（同一 elapsed 内可复现）。
	if !bytes.Equal(full[:doffOff], after[:doffOff]) {
		t.Fatal("bytes before written range changed unexpectedly")
	}
}

// TestSimulation_WriteMaskDistinguishesZero 验证"写 0"与"没写过"不同：
// 写入 0 必须生效，未写入的 0 区域必须继续由生成层填充。
func TestSimulation_WriteMaskDistinguishesZero(t *testing.T) {
	dev := loadFirstDevice(t)
	proto := newSimulationProtocolWithProfile(NewSimProfile(dev))
	if err := proto.Connect(); err != nil {
		t.Fatal(err)
	}
	defer proto.Disconnect()

	// 把 W1 左侧 POSITION_Name 的首字节写成 0。
	if err := proto.WriteArea(dev.PollGroups[0].DB, 96, []byte{0x00}); err != nil {
		t.Fatal(err)
	}
	got, err := proto.ReadArea(dev.PollGroups[0].DB, 96, 8)
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != 0x00 {
		t.Fatalf("explicit zero write not applied: 0x%02X", got[0])
	}
	// 其余 7 字节仍是 profile 填充，而不是被写缓冲的长度 1 截断。
	if got[1] == 0x00 {
		t.Fatalf("profile bytes after zero write were lost: % x", got)
	}
}

// TestSimProfile_DoffNo25sCycle 固定时钟下的 25 秒落筒周期。
//
// 相邻机位错开 2.5 秒：W1 的相位 = elapsed + 2.5，所以 W1 在
// elapsed=22.5 时从 1 跳到 2，之后每 25 秒 +1。
func TestSimProfile_DoffNo25sCycle(t *testing.T) {
	p := config.PointAddress{Field: "DatiBobine_DaWinder.Doff_No", Type: "uint16", Winder: 1, Side: "left"}
	cases := []struct {
		elapsed float64
		want    uint16
	}{
		{0, 1},
		{22.4, 1},
		{22.5, 2},
		{47.4, 2},
		{47.5, 3},
	}
	for _, c := range cases {
		got, _ := simValueFor(p, c.elapsed, simEpoch).(uint16)
		if got != c.want {
			t.Fatalf("elapsed %.1fs: Doff_No = %d, want %d", c.elapsed, got, c.want)
		}
	}
}
