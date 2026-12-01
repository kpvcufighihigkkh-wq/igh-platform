package sorting

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	logger.Init("debug")
	gin.SetMode(gin.TestMode)
	os.Exit(m.Run())
}

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.AutoMigrate(&model.Bobbin{}, &model.Grade{}, &model.Defect{}, &model.WeighingRule{},
		&model.Lot{}, &model.Trolley{}, &outbox.Op{})
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		sqlDB.Close()
	})
	return db
}

func TestGradeRank_Ordering(t *testing.T) {
	tests := []struct {
		better, worse string
	}{
		{"AAA", "AA"},
		{"AA", "AA1"},
		{"AA1", "AA2"},
		{"AA2", "A1"},
		{"A1", "A"},
	}
	for _, tt := range tests {
		if gradeRank[tt.better] >= gradeRank[tt.worse] {
			t.Errorf("%s should rank better (lower) than %s", tt.better, tt.worse)
		}
	}
}

func TestComputeFinalGrade_SortingOnly(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	db.Create(&model.Bobbin{ID: 1, SortingGrade: "AA"})
	h.computeFinalGrade(1)

	var b model.Bobbin
	db.First(&b, 1)
	if b.FinalGrade != "AA" {
		t.Fatalf("expected AA, got %q", b.FinalGrade)
	}
}

func TestComputeFinalGrade_WeightDegrades(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	db.Create(&model.Bobbin{ID: 2, SortingGrade: "AA", WeightGrade: "A1"})
	h.computeFinalGrade(2)

	var b model.Bobbin
	db.First(&b, 2)
	if b.FinalGrade != "A1" {
		t.Fatalf("expected A1 (worst of AA and A1), got %q", b.FinalGrade)
	}
}

func TestComputeFinalGrade_PassIgnored(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	db.Create(&model.Bobbin{ID: 3, SortingGrade: "AAA", WeightGrade: "pass"})
	h.computeFinalGrade(3)

	var b model.Bobbin
	db.First(&b, 3)
	if b.FinalGrade != "AAA" {
		t.Fatalf("expected AAA (pass should be ignored), got %q", b.FinalGrade)
	}
}

func TestComputeFinalGrade_EmptySorting_Noop(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	db.Create(&model.Bobbin{ID: 4})
	h.computeFinalGrade(4)

	var b model.Bobbin
	db.First(&b, 4)
	if b.FinalGrade != "" {
		t.Fatalf("expected empty final_grade when no sorting, got %q", b.FinalGrade)
	}
}

// 落在规则区间内就取该规则的等级（区间语义，旧用例固化的反向行为已废弃）。
func TestEvaluateWeightGrade_InRangeTakesRuleGrade(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	lotID := int64(1)
	db.Create(&model.WeighingRule{ID: 1, LotID: &lotID, MinWeight: 100, MaxWeight: 200, GradeCode: "A"})

	grade := h.evaluateWeightGrade(1, 150)
	if grade != "A" {
		t.Fatalf("expected A for weight in range, got %q", grade)
	}
}

// 越出所有区间判最低等级 A，不能沿用规则的等级（旧实现正是反的）。
func TestEvaluateWeightGrade_OutOfRangeIsDefect(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	lotID := int64(1)
	db.Create(&model.WeighingRule{ID: 1, LotID: &lotID, MinWeight: 100, MaxWeight: 200, GradeCode: "A1"})

	grade := h.evaluateWeightGrade(1, 250)
	if grade != "A" {
		t.Fatalf("expected A for weight outside all bands, got %q", grade)
	}
}

func TestEvaluateWeightGrade_NoRules(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	grade := h.evaluateWeightGrade(999, 150)
	if grade != "pass" {
		t.Fatalf("expected pass when no rules, got %q", grade)
	}
}

func TestSetSorting_HTTP(t *testing.T) {
	db := testDB(t)
	db.Create(&model.Bobbin{ID: 10, LotID: 1})

	r := gin.New()
	h := &handler{db: db}
	r.POST("/sorting", h.setSorting)

	body, _ := json.Marshal(sortingReq{BobbinID: 10, Grade: "AA2"})
	req := httptest.NewRequest(http.MethodPost, "/sorting", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var b model.Bobbin
	db.First(&b, 10)
	if b.SortingGrade != "AA2" {
		t.Errorf("sorting_grade = %q, want AA2", b.SortingGrade)
	}
	if b.CurrentPosition != "sorting" {
		t.Errorf("position = %q, want sorting", b.CurrentPosition)
	}
}

func TestSetSorting_BadRequest(t *testing.T) {
	db := testDB(t)
	r := gin.New()
	h := &handler{db: db}
	r.POST("/sorting", h.setSorting)

	req := httptest.NewRequest(http.MethodPost, "/sorting", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 400 {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestListBobbins_Pagination(t *testing.T) {
	db := testDB(t)
	for i := 1; i <= 5; i++ {
		db.Create(&model.Bobbin{ID: int64(i), LotID: 1})
	}

	r := gin.New()
	h := &handler{db: db}
	r.GET("/bobbins", h.listBobbins)

	req := httptest.NewRequest(http.MethodGet, "/bobbins?page=1&page_size=2", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp map[string]any
	json.Unmarshal(w.Body.Bytes(), &resp)
	data := resp["data"].(map[string]any)
	total := data["total"].(float64)
	items := data["items"].([]any)
	if int(total) != 5 {
		t.Errorf("total = %v, want 5", total)
	}
	if len(items) != 2 {
		t.Errorf("items count = %d, want 2", len(items))
	}
}

// TestSetSorting_ByBobbinCode 验证扫码流程：只有编码、没有自增 id。
//
// 扫码枪读的是标签上的编码，页面不该让人手打 id。
func TestSetSorting_ByBobbinCode(t *testing.T) {
	db := testDB(t)
	db.Create(&model.Bobbin{ID: 20, Code: "LOT1-L01-W1L-250416093015-001-01", LotID: 1})

	r := gin.New()
	h := &handler{db: db}
	r.POST("/sorting", h.setSorting)

	body, _ := json.Marshal(sortingReq{
		BobbinCode: "LOT1-L01-W1L-250416093015-001-01", Grade: "A",
	})
	req := httptest.NewRequest(http.MethodPost, "/sorting", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var b model.Bobbin
	db.First(&b, 20)
	if b.SortingGrade != "A" {
		t.Errorf("sorting_grade = %q, want A", b.SortingGrade)
	}
}

// TestSetSorting_UnknownCode 扫到库里没有的码必须 404，而不是静默成功。
func TestSetSorting_UnknownCode(t *testing.T) {
	db := testDB(t)
	r := gin.New()
	h := &handler{db: db}
	r.POST("/sorting", h.setSorting)

	body, _ := json.Marshal(sortingReq{BobbinCode: "NOT-EXIST", Grade: "A"})
	req := httptest.NewRequest(http.MethodPost, "/sorting", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

// TestSetSorting_MultipleDefects 验证多选缺陷按逗号拼接后原样入库。
//
// 现场允许多选，后端不做拆分：defect_code 是 varchar(32)，
// 拆分与定级规则属于业务，不该压在这一层。这里只保证字符串不被截断。
func TestSetSorting_MultipleDefects(t *testing.T) {
	db := testDB(t)
	db.Create(&model.Bobbin{ID: 30, Code: "C30", LotID: 1})

	r := gin.New()
	h := &handler{db: db}
	r.POST("/sorting", h.setSorting)

	body, _ := json.Marshal(sortingReq{BobbinCode: "C30", Grade: "B", DefectCode: "MAO,YOU"})
	req := httptest.NewRequest(http.MethodPost, "/sorting", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var b model.Bobbin
	db.First(&b, 30)
	if b.DefectCode != "MAO,YOU" {
		t.Errorf("defect_code = %q, want MAO,YOU", b.DefectCode)
	}
}

// 称重规则是「区间对应等级」：落在哪个区间取哪个等级，区间越窄等级越高，
// 全部区间之外判次品 A。旧实现方向相反，越出区间才取该规则等级。
func TestEvaluateWeightGrade_BandsMapToGrades(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	lotID := int64(1)
	for _, r := range []model.WeighingRule{
		{LotID: &lotID, GradeCode: "AAA", MinWeight: 3.15, MaxWeight: 3.25},
		{LotID: &lotID, GradeCode: "AA", MinWeight: 3.10, MaxWeight: 3.30},
		{LotID: &lotID, GradeCode: "A1", MinWeight: 3.00, MaxWeight: 3.40},
	} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		weight float64
		want   string
	}{
		{3.20, "AAA"},
		{3.15, "AAA"},
		{3.25, "AAA"},
		{3.27, "AA"},
		{3.35, "A1"},
		{3.50, "A"},
		{2.90, "A"},
	}
	for _, c := range cases {
		if got := h.evaluateWeightGrade(lotID, c.weight); got != c.want {
			t.Errorf("weight %.2f: got %q, want %q", c.weight, got, c.want)
		}
	}
}

// 批次规则优先于全局规则；没有规则时不判等。
func TestEvaluateWeightGrade_LotRulesOverrideGlobal(t *testing.T) {
	db := testDB(t)
	h := &handler{db: db}

	if err := db.Create(&model.WeighingRule{
		GradeCode: "AAA", MinWeight: 3.00, MaxWeight: 4.00,
	}).Error; err != nil {
		t.Fatal(err)
	}
	lotID := int64(2)
	if err := db.Create(&model.WeighingRule{
		LotID: &lotID, GradeCode: "AA", MinWeight: 3.10, MaxWeight: 3.30,
	}).Error; err != nil {
		t.Fatal(err)
	}

	if got := h.evaluateWeightGrade(lotID, 3.20); got != "AA" {
		t.Errorf("有批次规则时应取 AA，got %q", got)
	}
	if got := h.evaluateWeightGrade(99, 3.20); got != "AAA" {
		t.Errorf("无批次规则时应回退全局 AAA，got %q", got)
	}
	if got := h.evaluateWeightGrade(99, 5.00); got != "A" {
		t.Errorf("全局规则之外应判 A，got %q", got)
	}
}

// TestSetSorting_NoIdentifier 两者都不给必须 400。
func TestSetSorting_NoIdentifier(t *testing.T) {
	db := testDB(t)
	r := gin.New()
	h := &handler{db: db}
	r.POST("/sorting", h.setSorting)

	body, _ := json.Marshal(sortingReq{Grade: "A"})
	req := httptest.NewRequest(http.MethodPost, "/sorting", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
}

// TestSetSorting_EnqueuesOutbox 验证判级写入与 outbox 入队同一事务：
// 本地 rev+1，outbox 里出现一条带基础版本（旧 rev）的 sorting.set。
func TestSetSorting_EnqueuesOutbox(t *testing.T) {
	db := testDB(t)
	db.Create(&model.Bobbin{ID: 21, Code: "C21", Rev: 3})

	r := gin.New()
	h := &handler{db: db, edgeID: "edge-x"}
	r.POST("/sorting", h.setSorting)

	body, _ := json.Marshal(sortingReq{BobbinCode: "C21", Grade: "AA", DefectCode: "D1"})
	req := httptest.NewRequest(http.MethodPost, "/sorting", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	var b model.Bobbin
	db.First(&b, 21)
	if b.Rev != 4 {
		t.Fatalf("local rev = %d, want 4", b.Rev)
	}

	var op outbox.Op
	if err := db.First(&op).Error; err != nil {
		t.Fatalf("outbox 无记录: %v", err)
	}
	if op.EventType != outbox.EventSortingSet || op.BizKey != "C21" || op.BizRev != 3 {
		t.Fatalf("outbox op = %+v", op)
	}
	if want := outbox.OpKey("edge-x", outbox.EventSortingSet, "C21", 3); op.OpKey != want {
		t.Fatalf("op_key = %q, want %q", op.OpKey, want)
	}
}
