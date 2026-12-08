package middleware

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

var jwtSecret = []byte("igh-platform-secret-change-in-production")

func Logger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		logger.L.Infow("request",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
			"latency_ms", time.Since(start).Milliseconds(),
		)
	}
}

func APIKeyAuth(validKey string) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.GetHeader("X-API-Key")
		if key == "" || key != validKey {
			c.AbortWithStatusJSON(401, types.Response{Code: 401, Message: "invalid api key"})
			return
		}
		c.Next()
	}
}

func JWTAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		auth := c.GetHeader("Authorization")
		if auth == "" {
			if token := c.Query("token"); token != "" {
				auth = "Bearer " + token
			}
		}

		// Allow unauthenticated GET requests (read-only for board/station pages)
		if !strings.HasPrefix(auth, "Bearer ") {
			if c.Request.Method == "GET" {
				c.Set("role", "viewer")
				c.Next()
				return
			}
			c.AbortWithStatusJSON(401, types.Response{Code: 401, Message: "missing token"})
			return
		}

		tokenStr := strings.TrimPrefix(auth, "Bearer ")
		token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
			return jwtSecret, nil
		})
		if err != nil || !token.Valid {
			if c.Request.Method == "GET" {
				c.Set("role", "viewer")
				c.Next()
				return
			}
			c.AbortWithStatusJSON(401, types.Response{Code: 401, Message: "invalid token"})
			return
		}

		claims, ok := token.Claims.(jwt.MapClaims)
		if !ok {
			c.AbortWithStatusJSON(401, types.Response{Code: 401, Message: "invalid claims"})
			return
		}

		// 首登强制改密：口令未改前签发的令牌带 pwd=1。
		// 只放行"改自己的口令"这一个接口，其余业务接口一律拒绝——
		// 否则前端弹窗关掉就绕过了，等于没强制。
		if mustChange, _ := claims["pwd"].(bool); mustChange && !isPasswordChangePath(c) {
			c.AbortWithStatusJSON(403, types.Response{
				Code:    403,
				Message: "首次登录需先修改口令",
			})
			return
		}

		c.Set("user_id", claims["sub"])
		c.Set("role", claims["role"])
		c.Next()
	}
}

// isPasswordChangePath 判断是否是"用户改自己口令"的接口。
// 按路径尾段匹配：路由为 POST /admin/users/:id/change-password。
func isPasswordChangePath(c *gin.Context) bool {
	return c.Request.Method == "POST" &&
		strings.HasSuffix(strings.TrimSuffix(c.Request.URL.Path, "/"), "/change-password")
}

// GenerateToken 签发管理端令牌。mustChangePassword 为真时写入 pwd 声明，
// 让 JWTAuth 在网络层就把业务请求挡下来。
func GenerateToken(userID int64, username, role string, mustChangePassword bool) (string, error) {
	claims := jwt.MapClaims{
		"sub":      userID,
		"username": username,
		"role":     role,
		"exp":      time.Now().Add(24 * time.Hour).Unix(),
		"iat":      time.Now().Unix(),
	}
	if mustChangePassword {
		claims["pwd"] = true
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(jwtSecret)
}
