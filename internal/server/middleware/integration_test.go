package middleware

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/igh-platform/igh-platform/internal/server/service"
)

func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newAuthRouter(cfg service.IntegrationConfig) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/integration/v1", IntegrationAuth(cfg))
	g.GET("/lots", RequireScope("lots"), func(c *gin.Context) {
		c.JSON(200, gin.H{"code": 0})
	})
	g.GET("/meta", RequireScope("meta"), func(c *gin.Context) {
		c.JSON(200, gin.H{"code": 0})
	})
	return r
}

func doReq(r *gin.Engine, path string, headers map[string]string) int {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// TestIntegrationAuth 覆盖验收点 2 的鉴权矩阵。
func TestIntegrationAuth(t *testing.T) {
	const goodKey = "secret-key-1"
	const otherKey = "secret-key-2"
	cfg := service.IntegrationConfig{
		Enabled: true,
		Keys: []service.IntegrationKey{
			{Name: "erp", KeySHA256: hashKey(goodKey), Scopes: []string{"lots"}, Enabled: true},
			{Name: "off", KeySHA256: hashKey(otherKey), Scopes: []string{"lots"}, Enabled: false},
		},
	}
	r := newAuthRouter(cfg)

	if code := doReq(r, "/api/v1/integration/v1/lots", nil); code != 401 {
		t.Fatalf("无 key = %d, want 401", code)
	}
	if code := doReq(r, "/api/v1/integration/v1/lots", map[string]string{"X-API-Key": "wrong"}); code != 401 {
		t.Fatalf("错 key = %d, want 401", code)
	}
	if code := doReq(r, "/api/v1/integration/v1/lots", map[string]string{"X-API-Key": goodKey}); code != 200 {
		t.Fatalf("正确 key = %d, want 200", code)
	}
	if code := doReq(r, "/api/v1/integration/v1/lots", map[string]string{"Authorization": "Bearer " + goodKey}); code != 200 {
		t.Fatalf("Bearer = %d, want 200", code)
	}
	// scope 不含 meta → 403
	if code := doReq(r, "/api/v1/integration/v1/meta", map[string]string{"X-API-Key": goodKey}); code != 403 {
		t.Fatalf("越权 = %d, want 403", code)
	}
	// 停用 key → 401
	if code := doReq(r, "/api/v1/integration/v1/lots", map[string]string{"X-API-Key": otherKey}); code != 401 {
		t.Fatalf("停用 key = %d, want 401", code)
	}
	// query 传 token 一律拒绝，即使 header 正确。
	if code := doReq(r, "/api/v1/integration/v1/lots?token="+goodKey,
		map[string]string{"X-API-Key": goodKey}); code != 401 {
		t.Fatalf("query token = %d, want 401", code)
	}
	// 非 Bearer 的 Authorization 不应被当作可用凭证。
	if code := doReq(r, "/api/v1/integration/v1/lots", map[string]string{"Authorization": goodKey}); code != 401 {
		t.Fatalf("裸 Authorization = %d, want 401", code)
	}
}
