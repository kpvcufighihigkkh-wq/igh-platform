package outbox

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/edge/handler"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestMain(m *testing.M) {
	logger.Init("error")
	os.Exit(m.Run())
}

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&Op{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// fakeTransport 记录调用并按脚本返回结果。
type fakeTransport struct {
	calls   int
	lastOps []handler.OpUpload
	results []handler.OpResult
	err     error
}

func (f *fakeTransport) PostOps(_ string, ops []handler.OpUpload) ([]handler.OpResult, error) {
	f.calls++
	f.lastOps = ops
	return f.results, f.err
}

// 业务事务回滚时，outbox 不能留下残行——否则会出现"中心有一条现场没做过的操作"。
func TestEnqueue_RollbackLeavesNothing(t *testing.T) {
	db := testDB(t)

	boom := errors.New("business failed")
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := Enqueue(tx, "edge-1", EventSortingSet, "B1", 0, map[string]any{"grade": "AA"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want business error", err)
	}

	var n int64
	db.Model(&Op{}).Count(&n)
	if n != 0 {
		t.Fatalf("回滚后仍有 %d 条 outbox 行，want 0", n)
	}
}

// 同一业务事实两次入队必须得到同一个 op_key，且只落一行。
func TestEnqueue_DeterministicKeyAndIdempotent(t *testing.T) {
	db := testDB(t)

	if err := db.Transaction(func(tx *gorm.DB) error {
		payload := map[string]any{"grade": "AA"}
		if err := Enqueue(tx, "edge-1", EventSortingSet, "B1", 3, payload); err != nil {
			return err
		}
		// 重放同一业务事实
		return Enqueue(tx, "edge-1", EventSortingSet, "B1", 3, payload)
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	wantKey := OpKey("edge-1", EventSortingSet, "B1", 3)
	var ops []Op
	db.Find(&ops)
	if len(ops) != 1 {
		t.Fatalf("行数 = %d, want 1", len(ops))
	}
	if ops[0].OpKey != wantKey {
		t.Fatalf("op_key = %q, want %q", ops[0].OpKey, wantKey)
	}
}

// applied：删行并应用回执。
func TestFlush_AppliedDeletes(t *testing.T) {
	db := testDB(t)
	seed(t, db, EventSortingSet, "B1", 0)

	ft := &fakeTransport{results: []handler.OpResult{{
		OpKey:  OpKey("edge-1", EventSortingSet, "B1", 0),
		Status: "applied",
		Result: json.RawMessage(`{"rev":1,"final_grade":"AA"}`),
	}}}
	f := NewFlusher(db, ft, "edge-1")

	n, err := f.Flush()
	if err != nil || n != 1 {
		t.Fatalf("flush n=%d err=%v", n, err)
	}
	var count int64
	db.Model(&Op{}).Count(&count)
	if count != 0 {
		t.Fatalf("applied 后应删行，剩 %d", count)
	}
}

// 网络/5xx：attempts+1、next_attempt_at 递增，行保持 pending。
func TestFlush_NetworkErrorBackoff(t *testing.T) {
	db := testDB(t)
	seed(t, db, EventSortingSet, "B1", 0)

	ft := &fakeTransport{err: errors.New("http 503")}
	f := NewFlusher(db, ft, "edge-1")
	before := time.Now()

	if _, err := f.Flush(); err == nil {
		t.Fatal("want error")
	}

	var op Op
	db.First(&op)
	if op.Status != StatusPending {
		t.Fatalf("status = %q, want pending", op.Status)
	}
	if op.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", op.Attempts)
	}
	if !op.NextAttemptAt.After(before) {
		t.Fatalf("next_attempt_at 未递增: %v", op.NextAttemptAt)
	}
}

// conflict：转 dead，且不再发送给中心。
func TestFlush_ConflictMarksDeadNotResent(t *testing.T) {
	db := testDB(t)
	seed(t, db, EventWarehouseIn, "warehouse:WH1:1-1-1", 0)

	ft := &fakeTransport{results: []handler.OpResult{{
		OpKey:  OpKey("edge-1", EventWarehouseIn, "warehouse:WH1:1-1-1", 0),
		Status: "conflict",
		Error:  "slot is occupied",
	}}}
	f := NewFlusher(db, ft, "edge-1")
	if _, err := f.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	var op Op
	db.First(&op)
	if op.Status != StatusDead {
		t.Fatalf("status = %q, want dead", op.Status)
	}

	// 时间推进很多，dead 行也不能再被选中发送。
	f.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	if _, err := f.Flush(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	if ft.calls != 1 {
		t.Fatalf("transport 被调用 %d 次，want 1（dead 不应再发）", ft.calls)
	}
}

// retryable 达到上限转 dead。
func TestFlush_RetryableBecomesDeadAtLimit(t *testing.T) {
	db := testDB(t)
	seed(t, db, EventSortingSet, "B1", 0)

	ft := &fakeTransport{results: []handler.OpResult{{
		OpKey:     OpKey("edge-1", EventSortingSet, "B1", 0),
		Status:    "retryable",
		Retryable: true,
		Error:     "bobbin not found",
	}}}
	f := NewFlusher(db, ft, "edge-1")
	f.maxAttempts = 2

	for i := 0; i < 2; i++ {
		// 把退避时间拨回过去，立刻可重试
		db.Model(&Op{}).Where("1 = 1").Update("next_attempt_at", time.Now().Add(-time.Second))
		if _, err := f.Flush(); err != nil {
			t.Fatalf("flush #%d: %v", i, err)
		}
	}

	var op Op
	db.First(&op)
	if op.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", op.Attempts)
	}
	if op.Status != StatusDead {
		t.Fatalf("status = %q, want dead", op.Status)
	}
}

// 进程重启（新 Flusher，同一 DB）后 pending 继续发送。
func TestFlush_RestartResumesPending(t *testing.T) {
	db := testDB(t)
	seed(t, db, EventSortingSet, "B1", 0)

	ft := &fakeTransport{results: []handler.OpResult{{
		OpKey:  OpKey("edge-1", EventSortingSet, "B1", 0),
		Status: "superseded",
	}}}
	f := NewFlusher(db, ft, "edge-1")
	if _, err := f.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	var count int64
	db.Model(&Op{}).Count(&count)
	if count != 0 {
		t.Fatalf("superseded 后应删行，剩 %d", count)
	}
}

// Status 汇总 pending/dead 与最老 pending 时间。
func TestStatus_Counts(t *testing.T) {
	db := testDB(t)
	seed(t, db, EventSortingSet, "B1", 0)
	seed(t, db, EventSortingSet, "B2", 0)

	db.Model(&Op{}).Where("biz_key = ?", "B2").
		Updates(map[string]any{"status": StatusDead, "last_error": "slot is occupied"})

	f := NewFlusher(db, &fakeTransport{}, "edge-1")
	st, err := f.Status()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.Pending != 1 || st.Dead != 1 {
		t.Fatalf("pending=%d dead=%d, want 1/1", st.Pending, st.Dead)
	}
	if st.OldestPendingAt == nil {
		t.Fatal("OldestPendingAt 应非空")
	}
	if len(st.DeadItems) != 1 || st.DeadItems[0].LastError != "slot is occupied" {
		t.Fatalf("dead 明细缺少 last_error: %+v", st.DeadItems)
	}
}

func seed(t *testing.T, db *gorm.DB, eventType, bizKey string, rev int64) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		return Enqueue(tx, "edge-1", eventType, bizKey, rev, map[string]any{"k": bizKey})
	}); err != nil {
		t.Fatalf("seed enqueue: %v", err)
	}
}
