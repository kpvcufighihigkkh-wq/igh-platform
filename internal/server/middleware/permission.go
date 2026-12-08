package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/shared/types"
)

// 权限点命名：<资源>:read / <资源>:write。
//
// 资源名与前端页面、模块开关一一对应：现场看到 403 时，
// 把路径前缀对上资源名，就知道该给账号加哪个权限。
const (
	PermProductionRead  = "production:read"
	PermProductionWrite = "production:write"
	PermQualityRead     = "quality:read"
	PermQualityWrite    = "quality:write"
	PermWarehouseRead   = "warehouse:read"
	PermWarehouseWrite  = "warehouse:write"
	PermPackagingRead   = "packaging:read"
	PermPackagingWrite  = "packaging:write"
	PermMaintenanceRead = "maintenance:read"
	PermMaintenanceWr   = "maintenance:write"
	PermERPRead         = "erp:read"
	PermERPWrite        = "erp:write"
	PermVehicleRead     = "vehicle:read"
	PermVehicleWrite    = "vehicle:write"
	PermAlarmRead       = "alarm:read"
	PermAlarmWrite      = "alarm:write"
	PermDeviceRead      = "device:read"
	PermDeviceWrite     = "device:write"
	PermEdgeRead        = "edge:read"
	PermEdgeWrite       = "edge:write"
	PermSettingsRead    = "settings:read"
	PermSettingsWrite   = "settings:write"
	PermUserRead        = "user:read"
	PermUserWrite       = "user:write"
	PermStatsRead       = "stats:read"
	PermTraceRead       = "trace:read"
	PermLabelRead       = "label:read"
	PermLabelWrite      = "label:write"
)

// permissionSet 是某个角色拥有的权限点集合。"*" 表示全部。
type permissionSet map[string]bool

// rolePermissions 是接口权限矩阵。
//
// 为什么写死在代码里而不是做成可编辑配置：
// 这张表的每一项都对应"谁能改哪类业务数据"，改错会让工人能改别的人工位的数据，
// 或者让管理员把自己锁在门外。它属于产品定义，不是现场可调参数；
// 现场真正需要调的是"某个账号用哪个角色"，那由用户管理完成。
//
// 原则：
//   - 只读角色（viewer）只有 read；所有写接口一律拒绝
//   - 工位操作员只能写本工位的业务，其余模块只读；都需要看告警
//   - 配置类（点表、版本、用户）只有管理员能写
//   - 未登记的角色默认没有任何权限（拒绝优先，而不是默认放行）
var rolePermissions = map[string]permissionSet{
	"admin": {"*": true},

	// 卷绕：建批、落筒、装车；需要看质检与料车
	"winding_op": {
		PermProductionRead: true, PermProductionWrite: true,
		PermQualityRead: true, PermWarehouseRead: true, PermPackagingRead: true,
		PermAlarmRead: true, PermAlarmWrite: true,
		PermDeviceRead: true, PermStatsRead: true, PermTraceRead: true,
	},

	// 外检：判级、称重、打标；需要看批次与丝饼
	"sorting_op": {
		PermQualityRead: true, PermQualityWrite: true,
		PermProductionRead: true, PermPackagingRead: true,
		PermAlarmRead: true, PermAlarmWrite: true,
		PermDeviceRead: true, PermStatsRead: true, PermTraceRead: true,
	},

	// 包装：建单、上料、堆垛；上料走的是 production 模块的 bobbins/intake
	"packaging_op": {
		PermPackagingRead: true, PermPackagingWrite: true,
		PermProductionRead: true, PermProductionWrite: true,
		PermWarehouseRead: true, PermQualityRead: true,
		PermAlarmRead: true, PermAlarmWrite: true,
		PermDeviceRead: true, PermStatsRead: true, PermTraceRead: true,
	},

	// 仓储：出入库、库位；需要看批次与料车
	"warehouse_op": {
		PermWarehouseRead: true, PermWarehouseWrite: true,
		PermProductionRead: true, PermPackagingRead: true,
		PermAlarmRead: true, PermAlarmWrite: true,
		PermDeviceRead: true, PermStatsRead: true, PermTraceRead: true,
	},

	// 只读：看板与查询。settings:read 是看板取产线主数据所需，仅读。
	"viewer": {
		PermProductionRead: true, PermQualityRead: true, PermWarehouseRead: true,
		PermPackagingRead: true, PermMaintenanceRead: true, PermERPRead: true,
		PermVehicleRead: true, PermAlarmRead: true, PermDeviceRead: true,
		PermEdgeRead: true, PermSettingsRead: true, PermStatsRead: true,
		PermTraceRead: true, PermLabelRead: true,
	},
}

// CurrentRole 返回当前请求的角色编码。未登录的 GET 由 JWTAuth 置为 viewer。
func CurrentRole(c *gin.Context) string {
	if v, ok := c.Get("role"); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// HasPermission 判断角色是否拥有权限点。
func HasPermission(role, perm string) bool {
	set, ok := rolePermissions[role]
	if !ok {
		return false
	}
	return set["*"] || set[perm]
}

// ModulePermission 把请求方法翻译成读/写权限点：
// GET/HEAD 是读，其余（POST/PUT/PATCH/DELETE）都是写。
//
// 不按具体路由逐个登记：那种表会随着新接口不断增加而漏项，
// 而"新写的接口默认要求写权限"是更安全的方向。
func ModulePermission(c *gin.Context, module string) string {
	switch c.Request.Method {
	case http.MethodGet, http.MethodHead:
		return module + ":read"
	default:
		return module + ":write"
	}
}

// EnforceModule 校验当前角色能否对模块执行本次请求，不通过时直接 403。
func EnforceModule(c *gin.Context, module string) {
	// 改自己的口令不受模块权限限制：任何登录用户都必须能改密，
	// 否则"首登强制改密"会把非管理员永远锁在登录页。
	// 是否只能改自己由 handler 校验（本人或管理员）。
	if isPasswordChangePath(c) {
		return
	}
	if !HasPermission(CurrentRole(c), ModulePermission(c, module)) {
		c.AbortWithStatusJSON(http.StatusForbidden, types.Response{
			Code:    403,
			Message: "当前角色无权执行该操作",
		})
	}
}

// RequireModule 返回按模块读写权限校验的中间件。
func RequireModule(module string) gin.HandlerFunc {
	return func(c *gin.Context) {
		EnforceModule(c, module)
	}
}
