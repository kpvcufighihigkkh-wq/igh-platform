package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// newJWTRouter 模拟中心路由：一个普通业务接口 + 一个改密接口。
func newJWTRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1", JWTAuth())
	g.GET("/system/modules", func(c *gin.Context) { c.JSON(200, gin.H{"code": 0}) })
	g.POST("/admin/users/:id/change-password", func(c *gin.Context) { c.JSON(200, gin.H{"code": 0}) })
	return r
}

func doJWT(r *gin.Engine, method, path, token string) *httptest.ResponseRecorder {
	var req *http.Request
	if method == http.MethodPost {
		req = httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// 初始口令签发的令牌只能调改密接口，其余业务接口必须被挡下——
// 否则前端关掉改密弹窗就等于绕过强制改密。
func TestJWTAuth_MustChangePasswordGate(t *testing.T) {
	r := newJWTRouter()
	token, err := GenerateToken(1, "admin", "admin", true)
	if err != nil {
		t.Fatalf("token: %v", err)
	}

	if w := doJWT(r, http.MethodGet, "/api/v1/system/modules", token); w.Code != 403 {
		t.Fatalf("业务接口 = %d, want 403；body=%s", w.Code, w.Body.String())
	} else if !strings.Contains(w.Body.String(), "需先修改口令") {
		t.Fatalf("错误信息应提示先改密，实际 %s", w.Body.String())
	}

	if w := doJWT(r, http.MethodPost, "/api/v1/admin/users/1/change-password", token); w.Code != 200 {
		t.Fatalf("改密接口 = %d, want 200；body=%s", w.Code, w.Body.String())
	}
}

// 改密完成后重新签发的令牌不再带约束。
func TestJWTAuth_NormalTokenPasses(t *testing.T) {
	r := newJWTRouter()
	token, err := GenerateToken(1, "admin", "admin", false)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	if w := doJWT(r, http.MethodGet, "/api/v1/system/modules", token); w.Code != 200 {
		t.Fatalf("业务接口 = %d, want 200；body=%s", w.Code, w.Body.String())
	}
}
