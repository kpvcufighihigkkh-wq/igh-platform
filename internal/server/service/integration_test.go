package service

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func testIntegrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(
		&model.Lot{}, &model.Doffing{}, &model.Bobbin{},
		&model.Pallet{}, &model.PalletBobbin{},
		&model.Trolley{}, &model.ProductionLine{},
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	return db
}

func mustCreate(t *testing.T, db *gorm.DB, v any) {
	t.Helper()
	if err := db.Create(v).Error; err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationLotsCursorPagination 覆盖验收点 3：
// 5 条 lots（含同一 updated_at 并列），limit=2 连翻三页，
// 断言无重复无遗漏且顺序为 (watermark,id) ASC。
func TestIntegrationLotsCursorPagination(t *testing.T) {
	db := testIntegrationDB(t)
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	// 前三条同一水位，制造 id 兜底的并列场景。
	times := []time.Time{base, base, base, base.Add(time.Second), base.Add(2 * time.Second)}
	for i := range times {
		mustCreate(t, db, &model.Lot{
			Code: "L" + string(rune('1'+i)), Status: "active",
			CreatedAt: times[i], UpdatedAt: times[i],
		})
	}

	svc := NewIntegrationService(db, IntegrationConfig{})
	var got []string
	var cursor *IntegrationCursor
	for page := 0; page < 3; page++ {
		p, err := svc.ListLots(nil, cursor, 2, "")
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, it := range p.Items {
			got = append(got, it.Code)
		}
		if page < 2 {
			if !p.HasMore || p.NextCursor == "" {
				t.Fatalf("page %d: has_more=%v next_cursor=%q", page, p.HasMore, p.NextCursor)
			}
			c, err := DecodeIntegrationCursor(p.NextCursor)
			if err != nil {
				t.Fatalf("decode cursor: %v", err)
			}
			cursor = &c
		} else if p.HasMore {
			t.Fatalf("last page should not have more")
		}
	}

	want := []string{"L1", "L2", "L3", "L4", "L5"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// TestIntegrationSinceInclusive 确认 since 含边界（>=），cursor 严格大于。
func TestIntegrationSinceInclusive(t *testing.T) {
	db := testIntegrationDB(t)
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		mustCreate(t, db, &model.Lot{
			Code: "S" + string(rune('1'+i)), Status: "active",
			CreatedAt: base, UpdatedAt: base,
		})
	}
	svc := NewIntegrationService(db, IntegrationConfig{})

	// since 恰好等于水位：三条都必须包含。
	p, err := svc.ListLots(&base, nil, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 3 {
		t.Fatalf("since 边界应包含 3 条, got %d", len(p.Items))
	}

	// cursor 严格大于：水位相同但 id 更大才出。
	p1, err := svc.ListLots(nil, nil, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := DecodeIntegrationCursor(p1.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := svc.ListLots(nil, &c, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p2.Items) != 2 {
		t.Fatalf("cursor 严格大于应剩 2 条, got %d", len(p2.Items))
	}
	for _, it := range p2.Items {
		if it.Code == p1.Items[0].Code {
			t.Fatalf("cursor 翻页出现重复: %s", it.Code)
		}
	}
}

// TestIntegrationBobbinUpdateVisible 确认 bobbin 更新后（updated_at 推进）
// 能被增量再次拉到。这是"增量不漏数据"的核心。
func TestIntegrationBobbinUpdateVisible(t *testing.T) {
	db := testIntegrationDB(t)
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	lot := model.Lot{Code: "B-LOT", Status: "active", CreatedAt: base, UpdatedAt: base}
	mustCreate(t, db, &lot)
	b := model.Bobbin{
		Code: "B1", LotID: lot.ID, Status: "in_process",
		CurrentPosition: "winder", CreatedAt: base, UpdatedAt: base,
	}
	mustCreate(t, db, &b)

	svc := NewIntegrationService(db, IntegrationConfig{})
	after := base.Add(time.Minute)
	p, err := svc.ListBobbins(&after, nil, 10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 0 {
		t.Fatalf("未更新前不应出现在增量里, got %d", len(p.Items))
	}

	// 模拟业务更新：GORM 显式推进 updated_at。
	if err := db.Model(&model.Bobbin{}).Where("id = ?", b.ID).
		Updates(map[string]any{"weight": 1.25, "updated_at": base.Add(2 * time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	p, err = svc.ListBobbins(&after, nil, 10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 1 || p.Items[0].Code != "B1" {
		t.Fatalf("更新后应能被拉到, got %+v", p.Items)
	}
	if p.Items[0].Weight == nil || *p.Items[0].Weight != 1.25 {
		t.Fatalf("weight = %v", p.Items[0].Weight)
	}
}

// TestIntegrationDoffingKeyStable 覆盖验收点 4：
// 同一条记录的 doffing_key 多次请求稳定；end_time 为空时用 created_at 兜底并标注来源。
func TestIntegrationDoffingKeyStable(t *testing.T) {
	db := testIntegrationDB(t)
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	line := model.ProductionLine{Code: "L01", Name: "卷绕线01"}
	mustCreate(t, db, &line)
	lot := model.Lot{Code: "LOT-A", Status: "active", CreatedAt: base, UpdatedAt: base}
	mustCreate(t, db, &lot)

	end := base.Add(5 * time.Minute)
	d1 := model.Doffing{
		LineID: line.ID, LotID: lot.ID, WinderName: "winder-L01/W1/left",
		DoffNo: 1, EndTime: &end, BobbinCount: 8, CreatedAt: base,
	}
	mustCreate(t, db, &d1)
	d2 := model.Doffing{
		LineID: line.ID, LotID: lot.ID, WinderName: "winder-L01/W2/right",
		DoffNo: 2, EndTime: nil, BobbinCount: 8, CreatedAt: base,
	}
	mustCreate(t, db, &d2)

	svc := NewIntegrationService(db, IntegrationConfig{})
	p, err := svc.ListDoffings(nil, nil, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 {
		t.Fatalf("want 2, got %d", len(p.Items))
	}
	again, err := svc.ListDoffings(nil, nil, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for _, it := range p.Items {
		keys[it.WinderName] = it.DoffingKey
	}
	for _, it := range again.Items {
		if keys[it.WinderName] != it.DoffingKey {
			t.Fatalf("doffing_key 不稳定: %q vs %q", keys[it.WinderName], it.DoffingKey)
		}
	}
	for _, it := range p.Items {
		if it.WinderName == "winder-L01/W2/right" {
			if it.EndTime != nil {
				t.Fatalf("end_time 应为 null, got %v", *it.EndTime)
			}
			if it.EndTimeSource != "created_at" {
				t.Fatalf("end_time_source = %q, want created_at", it.EndTimeSource)
			}
		} else if it.EndTimeSource != "end_time" {
			t.Fatalf("end_time_source = %q, want end_time", it.EndTimeSource)
		}
	}
}

// TestIntegrationBobbinPalletCode 确认 bobbins 的 pallet_code 与 pallet_bobbins 一致，
// 且未上垛时为 null（显式空值语义）。
func TestIntegrationBobbinPalletCode(t *testing.T) {
	db := testIntegrationDB(t)
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	lot := model.Lot{Code: "LOT-P", Status: "active", CreatedAt: base, UpdatedAt: base}
	mustCreate(t, db, &lot)
	b1 := model.Bobbin{Code: "P1", LotID: lot.ID, Status: "packed", CreatedAt: base, UpdatedAt: base}
	b2 := model.Bobbin{Code: "P2", LotID: lot.ID, Status: "in_process", CreatedAt: base, UpdatedAt: base}
	mustCreate(t, db, &b1)
	mustCreate(t, db, &b2)
	pallet := model.Pallet{Code: "PLT-001", LotID: lot.ID, Status: "created", CreatedAt: base}
	mustCreate(t, db, &pallet)
	mustCreate(t, db, &model.PalletBobbin{PalletID: pallet.ID, BobbinID: b1.ID, CreatedAt: base})

	svc := NewIntegrationService(db, IntegrationConfig{})
	p, err := svc.ListBobbins(nil, nil, 10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range p.Items {
		switch it.Code {
		case "P1":
			if it.PalletCode == nil || *it.PalletCode != "PLT-001" {
				t.Fatalf("P1 pallet_code = %v", it.PalletCode)
			}
		case "P2":
			if it.PalletCode != nil {
				t.Fatalf("P2 pallet_code 应为 null, got %v", *it.PalletCode)
			}
		}
	}

	// 直接用 JSON 断言 null 而不是空串。
	raw, _ := json.Marshal(p.Items)
	if !strings.Contains(string(raw), `"pallet_code":null`) {
		t.Fatalf("JSON 空值应为 null: %s", string(raw))
	}
}

// TestIntegrationTimeFormat 确认统一东八区格式。
func TestIntegrationTimeFormat(t *testing.T) {
	shanghai := time.FixedZone("+08:00", 8*3600)
	v := time.Date(2026, 11, 30, 10, 0, 0, 0, shanghai)
	if got := FormatIntegrationTime(v); got != "2026-11-30 10:00:00 +08:00" {
		t.Fatalf("format = %q", got)
	}
	var nilTime *time.Time
	if got := FormatIntegrationTimePtr(nilTime); got != nil {
		t.Fatalf("nil 时间应为 nil, got %v", *got)
	}
}

// TestIntegrationCursorInvalid 覆盖非法 cursor。
func TestIntegrationCursorInvalid(t *testing.T) {
	for _, s := range []string{"", "!!!", "eyJpZCI6MX0"} {
		if _, err := DecodeIntegrationCursor(s); err == nil {
			t.Fatalf("cursor %q 应解析失败", s)
		}
	}
}

// TestNormalizeIntegrationLimit 覆盖 limit 默认值与上限钳制。
func TestNormalizeIntegrationLimit(t *testing.T) {
	cases := map[int]int{-3: 200, 0: 200, 7: 7, 500: 500, 900: 500}
	for in, want := range cases {
		if got := NormalizeIntegrationLimit(in); got != want {
			t.Fatalf("limit %d -> %d, want %d", in, got, want)
		}
	}
}

// TestIntegrationTrolleySnapshotMatchesProduction 覆盖验收点 4 的最后一条：
// trolleys 的 total/remain 与 ProductionService.ListTrolleys 一致。
func TestIntegrationTrolleySnapshotMatchesProduction(t *testing.T) {
	db := testIntegrationDB(t)
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	line := model.ProductionLine{Code: "L01", Name: "卷绕线01"}
	mustCreate(t, db, &line)
	lot := model.Lot{Code: "TL", Status: "active", CreatedAt: base, UpdatedAt: base}
	mustCreate(t, db, &lot)
	doff := model.Doffing{
		LineID: line.ID, LotID: lot.ID, WinderName: "winder-L01/W1/left",
		DoffNo: 1, BobbinCount: 4, CreatedAt: base,
	}
	mustCreate(t, db, &doff)
	idsRaw, _ := json.Marshal([]int64{doff.ID})
	trolley := model.Trolley{
		Number: 1, LotID: &lot.ID, LineID: &line.ID, DoffingIDs: string(idsRaw),
		Status: "loaded", LoadingTime: base, CreatedAt: base,
	}
	mustCreate(t, db, &trolley)
	for i := 0; i < 4; i++ {
		pos := "trolley"
		if i >= 2 {
			pos = "sorting"
		}
		detail := []byte(`{"trolley_id":` + strconv.FormatInt(trolley.ID, 10) + `}`)
		mustCreate(t, db, &model.Bobbin{
			Code: "TB" + string(rune('1'+i)), DoffingID: doff.ID, LotID: lot.ID,
			PlaceInWinder: i + 1, Status: "in_process", CurrentPosition: pos,
			PositionDetail: detail, CreatedAt: base, UpdatedAt: base,
		})
	}

	svc := NewIntegrationService(db, IntegrationConfig{})
	items, total, err := svc.ListTrolleySnapshot("TL", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("trolley snapshot total=%d items=%d", total, len(items))
	}
	prodItems, _, err := NewProductionService(db).ListTrolleys(lot.ID, "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(prodItems) != 1 {
		t.Fatalf("production list = %d", len(prodItems))
	}
	if items[0].TotalBobbins != prodItems[0].TotalBobbins ||
		items[0].RemainBobbins != prodItems[0].RemainBobbins ||
		items[0].Status != prodItems[0].Status {
		t.Fatalf("snapshot=%+v production=%+v", items[0], prodItems[0])
	}
	if items[0].TotalBobbins != 4 || items[0].RemainBobbins != 2 || items[0].Status != "partial" {
		t.Fatalf("派生值 = %+v", items[0])
	}
}
