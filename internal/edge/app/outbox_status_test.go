package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestMain(m *testing.M) {
	logger.Init("error")
	os.Exit(m.Run())
}

// TestOutboxStatus_ReportsBacklog 守的是现场判断依据：
// pending 大于 0 说明还有没传上去的手工操作；dead 明细要带原因。
func TestOutboxStatus_ReportsBacklog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open("file:app_outbox_status?mode=memory&cache=shared"), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&outbox.Op{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if err := outbox.Enqueue(db, "edge-1", outbox.EventSortingSet, "B1", 0, map[string]any{"grade": "AA"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := outbox.Enqueue(db, "edge-1", outbox.EventWarehouseIn, "warehouse:WH1:1-1-1", 0, map[string]any{}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	db.Model(&outbox.Op{}).Where("biz_key = ?", "warehouse:WH1:1-1-1").
		Updates(map[string]any{"status": outbox.StatusDead, "last_error": "slot is occupied"})

	f := outbox.NewFlusher(db, nil, "edge-1")
	r := gin.New()
	r.GET("/api/v1/edge/outbox/status", outboxStatusHandler(f))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/edge/outbox/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	var body struct {
		Data struct {
			Pending   int64             `json:"pending"`
			Dead      int64             `json:"dead"`
			DeadItems []outbox.DeadItem `json:"dead_items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Data.Pending != 1 || body.Data.Dead != 1 {
		t.Fatalf("pending=%d dead=%d, want 1/1", body.Data.Pending, body.Data.Dead)
	}
	if len(body.Data.DeadItems) != 1 || body.Data.DeadItems[0].LastError != "slot is occupied" {
		t.Fatalf("dead 明细 = %+v", body.Data.DeadItems)
	}
}
