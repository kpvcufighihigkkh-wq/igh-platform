package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// newPermRouter 用指定角色构造一个带权限守卫的路由。
func newPermRouter(role string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("role", role)
		c.Next()
	})
	r.GET("/api/v1/lots", RequireModule("production"), func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.POST("/api/v1/lots", RequireModule("production"), func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.POST("/api/v1/quality/sorting", RequireModule("quality"), func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/api/v1/alarms", RequireModule("alarm"), func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.PUT("/api/v1/alarms/1/acknowledge", RequireModule("alarm"), func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.POST("/api/v1/admin/users/2/change-password", RequireModule("user"), func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.POST("/api/v1/admin/users", RequireModule("user"), func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	return r
}

func permReq(r *gin.Engine, method, path string) int {
	req := httptest.NewRequest(method, path, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

// 权限矩阵的核心断言：写接口按角色放行/拒绝，读接口对只读角色开放。
func TestPermissionMatrix(t *testing.T) {
	cases := []struct {
		name   string
		role   string
		method string
		path   string
		want   int
	}{
		{"管理员可写批次", "admin", http.MethodPost, "/api/v1/lots", 200},
		{"卷绕员可写批次", "winding_op", http.MethodPost, "/api/v1/lots", 200},
		{"卷绕员不能判级", "winding_op", http.MethodPost, "/api/v1/quality/sorting", 403},
		{"外检员可判级", "sorting_op", http.MethodPost, "/api/v1/quality/sorting", 200},
		{"外检员不能建批", "sorting_op", http.MethodPost, "/api/v1/lots", 403},
		{"仓库员不能建批", "warehouse_op", http.MethodPost, "/api/v1/lots", 403},
		{"只读角色可读批次", "viewer", http.MethodGet, "/api/v1/lots", 200},
		{"只读角色不能建批", "viewer", http.MethodPost, "/api/v1/lots", 403},
		{"未登记角色读也拒绝", "ghost", http.MethodGet, "/api/v1/lots", 403},
		{"无角色标识读也拒绝", "", http.MethodGet, "/api/v1/lots", 403},
		{"操作员可确认告警", "warehouse_op", http.MethodPut, "/api/v1/alarms/1/acknowledge", 200},
		{"只读角色只能查看告警", "viewer", http.MethodGet, "/api/v1/alarms", 200},
		{"只读角色不能确认告警", "viewer", http.MethodPut, "/api/v1/alarms/1/acknowledge", 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := permReq(newPermRouter(c.role), c.method, c.path); got != c.want {
				t.Fatalf("%s %s role=%s: got %d, want %d", c.method, c.path, c.role, got, c.want)
			}
		})
	}
}

// 改自己的口令不查模块权限：首登强制改密必须对所有角色可用，
// 但要建用户仍然只有管理员。
func TestPermission_ChangePasswordExempt(t *testing.T) {
	for _, role := range []string{"viewer", "winding_op", "warehouse_op"} {
		r := newPermRouter(role)
		if got := permReq(r, http.MethodPost, "/api/v1/admin/users/2/change-password"); got != 200 {
			t.Fatalf("role=%s 改自己口令被拒: %d", role, got)
		}
		if got := permReq(r, http.MethodPost, "/api/v1/admin/users"); got != 403 {
			t.Fatalf("role=%s 建用户应被拒: %d", role, got)
		}
	}
	// 管理员两样都可以
	r := newPermRouter("admin")
	if got := permReq(r, http.MethodPost, "/api/v1/admin/users"); got != 200 {
		t.Fatalf("管理员建用户被拒: %d", got)
	}
}

func TestHasPermission(t *testing.T) {
	if !HasPermission("admin", PermUserWrite) {
		t.Fatal("admin 应拥有全部权限")
	}
	if HasPermission("viewer", PermProductionWrite) {
		t.Fatal("viewer 不应有写权限")
	}
	if !HasPermission("packaging_op", PermProductionWrite) {
		t.Fatal("包装员需 production 写权限（丝饼上料）")
	}
	if HasPermission("packaging_op", PermUserWrite) {
		t.Fatal("包装员不应能管理用户")
	}
}
