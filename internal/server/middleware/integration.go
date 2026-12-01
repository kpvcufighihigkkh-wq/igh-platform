package middleware

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

// integrationScopes 是鉴权成功后写入 gin.Context 的权限列表。
const integrationScopes = "integration_scopes"

// IntegrationAuth 校验 ERP 对外 API 的独立凭证。
//
// 为什么不能复用 JWTAuth：
//  1. 那个中间件对无 token 的 GET 直接放行（见 auth.go），对外接口等于裸奔；
//  2. 它接受 ?token= 查询参数，而对外接口不能把凭证写进 URL
//     （会进浏览器历史、代理日志、监控系统）；
//  3. 凭证体系不同：这里只认配置里的 SHA-256 摘要，不认 JWT。
//
// 匹配用常量时间比较，避免按字节提前返回泄露摘要前缀。
func IntegrationAuth(cfg service.IntegrationConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 显式拒绝 query 传 token，即使 header 里也带了正确 key：
		// 允许一次，客户就会把 key 拼进 URL，之后只能靠日志泄露才发现。
		if c.Query("token") != "" {
			abortIntegration(c, 401, "token in query is not supported; use Authorization: Bearer or X-API-Key")
			return
		}

		rawKey := integrationCredential(c)
		if rawKey == "" {
			abortIntegration(c, 401, "missing api key")
			return
		}

		sum := sha256.Sum256([]byte(rawKey))
		gotHex := hex.EncodeToString(sum[:])

		var matched *service.IntegrationKey
		for i := range cfg.Keys {
			k := &cfg.Keys[i]
			// 长度先比：ConstantTimeCompare 对不等长直接返回 0，
			// 这里显式判断只是为了不把长度差异混进时序语义之外的地方。
			if len(k.KeySHA256) != len(gotHex) {
				continue
			}
			if subtle.ConstantTimeCompare([]byte(k.KeySHA256), []byte(gotHex)) == 1 {
				matched = k
				break
			}
		}
		if matched == nil {
			abortIntegration(c, 401, "invalid api key")
			return
		}
		if !matched.Enabled {
			abortIntegration(c, 401, "api key disabled")
			return
		}

		// 只记录 key 名称，绝不记录 token：日志会被打包、转发、长期保留。
		// 守卫 nil：单元测试不初始化全局 logger，鉴权逻辑不该依赖日志可用。
		if logger.L != nil {
			logger.L.Infow("integration api access",
				"key", matched.Name, "method", c.Request.Method, "path", c.Request.URL.Path)
		}

		c.Set(integrationScopes, matched.Scopes)
		c.Next()
	}
}

// integrationCredential 取凭证。只接受两种标准位置：
// Authorization: Bearer <key> 或 X-API-Key: <key>。
// 裸 Authorization 值不被接受，避免客户把 "Bearer" 漏掉后产生歧义。
func integrationCredential(c *gin.Context) string {
	if auth := strings.TrimSpace(c.GetHeader("Authorization")); auth != "" {
		if strings.HasPrefix(auth, "Bearer ") {
			return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
		return ""
	}
	return strings.TrimSpace(c.GetHeader("X-API-Key"))
}

// RequireScope 按资源校验 key 的权限，越权 403。
//
// 默认拒绝：没有显式授予的 scope 一律不可访问。这样新增资源时
// 忘记配 scope 的后果是"客户拿不到"，而不是"客户能拿到所有"。
func RequireScope(scope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		v, ok := c.Get(integrationScopes)
		if !ok {
			// 没经过 IntegrationAuth：按未认证处理，不能当成"无 scope 但放行"。
			abortIntegration(c, 401, "missing api key")
			return
		}
		scopes, _ := v.([]string)
		for _, s := range scopes {
			if s == scope {
				c.Next()
				return
			}
		}
		abortIntegration(c, 403, "api key scope does not allow resource: "+scope)
	}
}

func abortIntegration(c *gin.Context, status int, msg string) {
	c.AbortWithStatusJSON(status, types.Response{Code: status, Message: msg})
}
