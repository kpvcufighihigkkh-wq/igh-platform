package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&model.Lot{}, &model.Doffing{}, &model.Bobbin{},
		&model.Pallet{}, &model.PalletBobbin{}, &model.Trolley{}, &model.ProductionLine{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	return db
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func testConfig() service.IntegrationConfig {
	return service.IntegrationConfig{
		Enabled: true,
		Keys: []service.IntegrationKey{{
			Name: "erp", KeySHA256: sha("k1"),
			Scopes: []string{"meta", "lots", "doffings", "bobbins", "pallets", "trolleys"},
			Enabled: true,
		}},
	}
}

func newTestRouter(db *gorm.DB, cfg service.IntegrationConfig) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Mount(r.Group("/api/v1"), db, cfg)
	return r
}

func get(t *testing.T, r *gin.Engine, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

type listEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Items      []map[string]any `json:"items"`
		NextCursor string           `json:"next_cursor"`
		HasMore    bool             `json:"has_more"`
		ServerTime string           `json:"server_time"`
	} `json:"data"`
}

// TestIntegrationMountDisabled 覆盖验收点 2：enabled=false 时路由 404。
func TestIntegrationMountDisabled(t *testing.T) {
	db := testDB(t)
	r := newTestRouter(db, service.IntegrationConfig{Enabled: false})
	w := get(t, r, "/api/v1/integration/v1/lots", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("disabled 路由 = %d, want 404", w.Code)
	}
}

// TestIntegrationHandlerAuthAndShape 覆盖 401/200/403 与统一响应形状。
func TestIntegrationHandlerAuthAndShape(t *testing.T) {
	db := testDB(t)
	r := newTestRouter(db, testConfig())

	if w := get(t, r, "/api/v1/integration/v1/lots", nil); w.Code != 401 {
		t.Fatalf("无 key = %d, want 401", w.Code)
	}
	w := get(t, r, "/api/v1/integration/v1/lots", map[string]string{"X-API-Key": "k1"})
	if w.Code != 200 {
		t.Fatalf("正确 key = %d, body=%s", w.Code, w.Body.String())
	}
	var env listEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Code != 0 || env.Message == "" {
		t.Fatalf("envelope = %+v", env)
	}
	if env.Data.Items == nil {
		t.Fatalf("items 应为数组而不是 null")
	}
	if _, err := time.Parse("2006-01-02 15:04:05 -07:00", env.Data.ServerTime); err != nil {
		t.Fatalf("server_time %q 格式不符: %v", env.Data.ServerTime, err)
	}

	// 越权 scope：新建只含 lots 的 key 请求 doffings。
	cfg := testConfig()
	cfg.Keys[0].Scopes = []string{"lots"}
	limited := newTestRouter(db, cfg)
	if w := get(t, limited, "/api/v1/integration/v1/doffings", map[string]string{"X-API-Key": "k1"}); w.Code != 403 {
		t.Fatalf("越权 = %d, want 403", w.Code)
	}
}

// TestIntegrationHandlerBadCursorAndLimit 覆盖 400 与 limit 上限钳制。
func TestIntegrationHandlerBadCursorAndLimit(t *testing.T) {
	db := testDB(t)
	base := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	// 501 条：limit=1000 应钳到 500，has_more=true。
	for i := 0; i < 501; i++ {
		if err := db.Create(&model.Lot{
			Code: "L" + strconv.Itoa(i), Status: "active",
			CreatedAt: base.Add(time.Duration(i) * time.Second),
			UpdatedAt: base.Add(time.Duration(i) * time.Second),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	r := newTestRouter(db, testConfig())
	h := map[string]string{"X-API-Key": "k1"}

	if w := get(t, r, "/api/v1/integration/v1/lots?cursor=bad!", h); w.Code != 400 {
		t.Fatalf("非法 cursor = %d, want 400", w.Code)
	}
	if w := get(t, r, "/api/v1/integration/v1/lots?limit=abc", h); w.Code != 400 {
		t.Fatalf("非法 limit = %d, want 400", w.Code)
	}
	w := get(t, r, "/api/v1/integration/v1/lots?limit=1000", h)
	if w.Code != 200 {
		t.Fatalf("limit 钳制请求 = %d, body=%s", w.Code, w.Body.String())
	}
	var env listEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Items) != 500 || !env.Data.HasMore || env.Data.NextCursor == "" {
		t.Fatalf("limit 钳制后 items=%d has_more=%v", len(env.Data.Items), env.Data.HasMore)
	}
}

// TestIntegrationMeta 确认 meta 返回资源清单与水位字段。
func TestIntegrationMeta(t *testing.T) {
	db := testDB(t)
	r := newTestRouter(db, testConfig())
	w := get(t, r, "/api/v1/integration/v1/meta", map[string]string{"X-API-Key": "k1"})
	if w.Code != 200 {
		t.Fatalf("meta = %d, body=%s", w.Code, w.Body.String())
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			Resources []struct {
				Name      string `json:"name"`
				Watermark string `json:"watermark"`
				Cursor    bool   `json:"cursor"`
			} `json:"resources"`
			TimeFormat string `json:"time_format"`
			MaxLimit   int    `json:"max_limit"`
			ServerTime string `json:"server_time"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Data.TimeFormat != "2006-01-02 15:04:05 -07:00" {
		t.Fatalf("time_format = %q", env.Data.TimeFormat)
	}
	if env.Data.MaxLimit != 500 {
		t.Fatalf("max_limit = %d", env.Data.MaxLimit)
	}
	found := map[string]string{}
	for _, res := range env.Data.Resources {
		found[res.Name] = res.Watermark
	}
	want := map[string]string{
		"lots": "updated_at", "bobbins": "updated_at",
		"doffings": "created_at", "pallets": "created_at",
		"trolleys": "",
	}
	for name, wm := range want {
		got, ok := found[name]
		if !ok {
			t.Fatalf("meta 缺少资源 %s", name)
		}
		if got != wm {
			t.Fatalf("%s watermark = %q, want %q", name, got, wm)
		}
	}
}
