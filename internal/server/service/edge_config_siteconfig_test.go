package service

import (
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/siteconfig"
	"gorm.io/gorm"
)

// siteConfigDB 用内存 sqlite 建出与中心一致的表结构。
func siteConfigDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:siteconfig?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.EdgeNodeConfig{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	return db
}

// windingInstanceFile 返回仓库里真实点表的绝对路径。
// 不用相对路径：go test 的工作目录是包目录，不同 runner 下不可靠。
func windingInstanceFile(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "configs", "devices", "instances", "spinning_sides.yaml")
}

// TestSaveSiteConfig_PreservesTwinReadBlocksHandshake 守住"改一个字段名，
// 点表的其余配置不能被保存流程重建丢掉"这条约束。
//
// 背景：现场配置在中心是按 JSON 整份存储的。前端若按白名单重建设备对象，
// read_blocks / handshake / twin 会在保存时静默消失——界面显示保存成功，
// 但边端拿到的新配置已经没有双胞胎布局或握手序列，PLC 读不到数据。
// 这里用真实点表 spinning_sides.yaml（含 winder-L01 的 twin）走一遍
// 保存 → 读取 → 改字段名 → 再保存 → 再读取，并对三段做深比较。
func TestSaveSiteConfig_PreservesTwinReadBlocksHandshake(t *testing.T) {
	doc, err := config.LoadPLCInstances(windingInstanceFile(t))
	if err != nil {
		t.Fatalf("load spinning_sides.yaml: %v", err)
	}
	if len(doc.Devices) == 0 {
		t.Fatal("点表为空，测试数据不对")
	}

	// 点表文件只描述布局；read_blocks / handshake 来自设备配置。
	// 这里补到 winder-L01 上，确保它们也进入同一个保存流程。
	var target *config.PLCDevice
	for i := range doc.Devices {
		if doc.Devices[i].Code == "winder-L01" {
			target = &doc.Devices[i]
			break
		}
	}
	if target == nil {
		t.Fatal("spinning_sides.yaml 缺少 winder-L01")
	}
	if target.Twin == nil {
		t.Fatal("winder-L01 应带 twin 布局")
	}
	target.ReadBlocks = []config.PLCReadBlock{{DB: 555, Start: 0, Size: 64, Tag: "winder"}}
	target.Handshake = []config.PLCHandshakeStep{
		{Wait: &config.PLCWait{Point: "DatiBobine_DaWinder.Start", Value: 1}, Action: "read"},
		{Write: &config.PLCWrite{Point: "DatiBobine_DaWinder.Done", Value: 1}},
	}

	svc := NewEdgeConfigService(siteConfigDB(t))
	edgeCode := "dev-edge-01"

	version, problems, err := svc.SaveSiteConfig(edgeCode, &siteconfig.Document{PLC: doc.Devices, Remark: "初始导入"}, "tester")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("真实点表未通过校验：%v", problems)
	}
	if version != 1 {
		t.Fatalf("version = %d, want 1", version)
	}

	before, err := svc.GetSiteConfig(edgeCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	snapshot := findDevice(t, before.PLC, "winder-L01")
	wantRead, wantHandshake, wantTwin := snapshot.ReadBlocks, snapshot.Handshake, snapshot.Twin

	// 模拟页面：只改一个字段名，其余原样提交
	before.PLC = append([]config.PLCDevice(nil), before.PLC...)
	edited := findDevice(t, before.PLC, "winder-L01")
	if len(edited.PollGroups) == 0 || len(edited.PollGroups[0].Points) == 0 {
		t.Fatal("winder-L01 应有可编辑的字段")
	}
	// 保存改名前的值：snapshot 与 edited 指向同一份数据，后面会一起变
	originalName := edited.PollGroups[0].Points[0].Name
	edited.PollGroups[0].Points[0].Name = originalName + "-renamed"
	before.Remark = "改字段名"

	v2, problems, err := svc.SaveSiteConfig(edgeCode, before, "tester")
	if err != nil {
		t.Fatalf("save edited: %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("改名后校验失败：%v", problems)
	}
	if v2 != 2 {
		t.Fatalf("version = %d, want 2", v2)
	}

	after, err := svc.GetSiteConfig(edgeCode)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	got := findDevice(t, after.PLC, "winder-L01")

	if !reflect.DeepEqual(got.ReadBlocks, wantRead) {
		t.Errorf("read_blocks 被改写：\n before=%+v\n after =%+v", wantRead, got.ReadBlocks)
	}
	if !reflect.DeepEqual(got.Handshake, wantHandshake) {
		t.Errorf("handshake 被改写：\n before=%+v\n after =%+v", wantHandshake, got.Handshake)
	}
	if !reflect.DeepEqual(got.Twin, wantTwin) {
		t.Errorf("twin 被改写：\n before=%+v\n after =%+v", wantTwin, got.Twin)
	}
	if got.PollGroups[0].Points[0].Name != originalName+"-renamed" {
		t.Errorf("字段名未按预期修改：%q", got.PollGroups[0].Points[0].Name)
	}
}

func findDevice(t *testing.T, devices []config.PLCDevice, code string) *config.PLCDevice {
	t.Helper()
	for i := range devices {
		if devices[i].Code == code {
			return &devices[i]
		}
	}
	t.Fatalf("设备 %s 不在配置里", code)
	return nil
}

// 告警规则跟点表一起落在同一份 JSON 里。这里走完整的保存 → 读取，
// 守住"规则能存进去、读回来不丢字段"这条链路（边端靠它判断告警起落）。
func TestSaveSiteConfig_AlarmsRoundTrip(t *testing.T) {
	svc := NewEdgeConfigService(siteConfigDB(t))
	edgeCode := "dev-edge-alarm"

	doc := &siteconfig.Document{
		PLC: []config.PLCDevice{{
			Code: "winder-L01", Host: "10.0.0.10", Port: 102,
			PollGroups: []config.PLCPollGroup{{
				Name: "status", DB: 1, Start: 0, Length: 2,
				Points: []config.PLCPoint{{Name: "Alarm", Offset: 0, Type: "bool", Bit: 0}},
			}},
		}},
		Alarms: []siteconfig.AlarmRule{{
			Device:     "winder-L01",
			Point:      "status/Alarm",
			Code:       "ALM-01",
			Level:      "urgent",
			Message:    "断丝",
			Suggestion: "检查丝路",
		}},
	}

	version, problems, err := svc.SaveSiteConfig(edgeCode, doc, "tester")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("校验失败：%v", problems)
	}
	if version != 1 {
		t.Fatalf("version = %d, want 1", version)
	}

	got, err := svc.GetSiteConfig(edgeCode)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Alarms) != 1 {
		t.Fatalf("alarms = %+v, want 1 条", got.Alarms)
	}
	want := doc.Alarms[0]
	if got.Alarms[0] != want {
		t.Fatalf("规则读回不一致：got %+v want %+v", got.Alarms[0], want)
	}
}
