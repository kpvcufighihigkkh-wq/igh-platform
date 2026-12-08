package api

import (
	"path/filepath"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/server/api/admin"
	"github.com/igh-platform/igh-platform/internal/server/api/alarm"
	"github.com/igh-platform/igh-platform/internal/server/api/device"
	edgemgmt "github.com/igh-platform/igh-platform/internal/server/api/edge"
	"github.com/igh-platform/igh-platform/internal/server/api/erp"
	"github.com/igh-platform/igh-platform/internal/server/api/integration"
	"github.com/igh-platform/igh-platform/internal/server/api/label"
	"github.com/igh-platform/igh-platform/internal/server/api/maintenance"
	"github.com/igh-platform/igh-platform/internal/server/api/order"
	"github.com/igh-platform/igh-platform/internal/server/api/production"
	"github.com/igh-platform/igh-platform/internal/server/api/quality"
	"github.com/igh-platform/igh-platform/internal/server/api/stats"
	"github.com/igh-platform/igh-platform/internal/server/api/trace"
	"github.com/igh-platform/igh-platform/internal/server/api/user"
	"github.com/igh-platform/igh-platform/internal/server/api/vehicle"
	"github.com/igh-platform/igh-platform/internal/server/api/vision"
	"github.com/igh-platform/igh-platform/internal/server/api/warehouse"
	"github.com/igh-platform/igh-platform/internal/server/archive"
	"github.com/igh-platform/igh-platform/internal/server/database"
	"github.com/igh-platform/igh-platform/internal/server/eventbus"
	"github.com/igh-platform/igh-platform/internal/server/ha"
	"github.com/igh-platform/igh-platform/internal/server/middleware"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/server/ws"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"gorm.io/gorm"
)

func NewRouter(cfg *config.ProjectConfig, hub *ws.Hub, db *gorm.DB, dbPool *database.FailoverPool, dispatcher *eventbus.Dispatcher, haManager *ha.Manager, erpSvc *service.ERPService, archiver *archive.Service, integrationCfg service.IntegrationConfig) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery(), middleware.Logger(), middleware.Metrics())

	r.GET("/health", func(c *gin.Context) {
		body := gin.H{"status": "ok", "ha": haManager.GetStatus()}
		// 数据库健康很关键：双机切换后运维要能一眼看出中心连的是哪台库，
		// 而不是靠翻日志判断"到底切没切过去"。
		if dbPool != nil {
			body["database"] = dbPool.Status()
		}
		c.JSON(200, body)
	})
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))

	v1 := r.Group("/api/v1")

	// Public
	v1.POST("/auth/login", handleLogin(cfg, db))

	// Station identify (no auth needed - for IP-based auto-detection)
	adminSvc := service.NewAdminService(db)
	logPath := logger.LogPath(filepath.Join(config.ConfigDir(), "..", "logs"))
	v1.GET("/station/identify", func(c *gin.Context) {
		ip := c.ClientIP()
		binding, err := adminSvc.IdentifyStation(ip)
		if err != nil {
			c.JSON(200, gin.H{"code": 0, "data": gin.H{"identified": false, "ip": ip}})
			return
		}
		c.JSON(200, gin.H{"code": 0, "data": gin.H{"identified": true, "ip": ip, "station": binding}})
	})

	// Edge (API-Key)
	edgeSvc := service.NewEdgeService(db)
	cfgSvc := service.NewEdgeConfigService(db)
	edgeEventSvc := service.NewEdgeEventService(db)
	dataDir := filepath.Join(filepath.Dir(config.ConfigDir()), "data")
	relSvc := service.NewEdgeReleaseService(db, dataDir)
	edge := v1.Group("/edge", middleware.APIKeyAuth(cfg.Server.APIKey))
	{
		edge.POST("/register", handleEdgeRegister(hub, edgeSvc))
		edge.POST("/heartbeat", handleEdgeHeartbeat(hub, edgeSvc, cfgSvc, relSvc))
		edge.POST("/upload", handleEdgeUpload(hub, dispatcher, edgeEventSvc))
		edge.POST("/upload/batch", handleEdgeUploadBatch(hub, dispatcher, edgeEventSvc))
		// 手工业务操作上行（判级/称重/装车/仓库出入库）：
		// 与 PLC 事件通道并行，按业务事实幂等。
		edge.POST("/ops/batch", handleEdgeOpsBatch(db))
		edge.POST("/command/ack", handleCommandAck(edgeSvc))
		edge.GET("/release/download/:version", handleReleaseDownload(relSvc))
		registerEdgeSyncRoutes(edge, db)
	}

	// ERP 对外只读拉取 API。
	//
	// 独立路由组 + 独立凭证：不复用边端 X-API-Key，也不复用 JWTAuth
	// （后者对无 token 的 GET 直接放行）。未启用时整组不注册（404）。
	integration.Mount(v1, db, integrationCfg)

	// Management (JWT)
	mgmt := v1.Group("", middleware.JWTAuth())
	{
		// 实时推送与边端待核对记录：只读资源，按读权限放行。
		mgmt.GET("/ws", middleware.RequireModule("stats"), handleWebSocket(hub))
		mgmt.GET("/edge/ops/dead", middleware.RequireModule("edge"), handleEdgeOpsDead(db))

		// System (always enabled)
		mgmt.GET("/system/modules", middleware.RequireModule("settings"), handleModules(cfg))

		// Alarms (always enabled)
		alarmSvc := service.NewAlarmService(db)
		alarmHandler := alarm.NewHandler(alarmSvc)
		alarmHandler.RegisterRoutes(mgmt.Group("", middleware.RequireModule("alarm")))

		// Labels (always enabled)
		// 打印机列表来自 project.yaml 的 printers，前端只传编码，
		// 改地址不用重新发版前端。
		labelPrinters := make([]service.PrinterConfig, 0, len(cfg.Printers))
		for _, p := range cfg.Printers {
			labelPrinters = append(labelPrinters, service.PrinterConfig{
				Code: p.Code, Name: p.Name, Host: p.Host, Port: p.Port,
			})
		}
		labelSvc := service.NewLabelService(config.ConfigDir(), labelPrinters)
		labelHandler := label.NewHandler(labelSvc)
		labelHandler.RegisterRoutes(mgmt.Group("", middleware.RequireModule("label")))

		// Winding/Production (guarded by winding module + production permission)
		prodSvc := service.NewProductionService(db)
		prodHandler := production.NewHandler(prodSvc)
		prodHandler.RegisterRoutes(mgmt, apiGuard(cfg, "winding", "production"))

		// Quality
		qualSvc := service.NewQualityService(db)
		qualHandler := quality.NewHandler(qualSvc)
		qualHandler.RegisterRoutes(mgmt, apiGuard(cfg, "quality", "quality"))

		visionSvc := service.NewVisionService(visionConfig(cfg))
		visionHandler := vision.NewHandler(qualSvc, visionSvc)
		visionHandler.RegisterRoutes(mgmt, apiGuard(cfg, "quality", "quality"))

		// Warehouse
		whSvc := service.NewWarehouseService(db)
		whHandler := warehouse.NewHandler(whSvc, cfg.Archive.EventDays)
		whHandler.RegisterRoutes(mgmt, apiGuard(cfg, "warehouse", "warehouse"))

		// Packaging
		orderSvc := service.NewOrderService(db)
		orderHandler := order.NewHandler(orderSvc)
		orderHandler.RegisterRoutes(mgmt, apiGuard(cfg, "packaging", "packaging"))

		// ERP
		// 服务由 main 构造后注入：dispatcher 入队与这里查询/重试必须用同一份配置，
		// 否则会出现"入队按 A 配置、推送按 B 配置"的漂移。
		erpHandler := erp.NewHandler(erpSvc)
		erpHandler.RegisterRoutes(mgmt, apiGuard(cfg, "erp", "erp"))

		// Maintenance
		mtSvc := service.NewMaintenanceService(db)
		mtHandler := maintenance.NewHandler(mtSvc)
		mtHandler.RegisterRoutes(mgmt, apiGuard(cfg, "maintenance", "maintenance"))

		// Edge management (always enabled)
		edgeHandler := edgemgmt.NewHandler(edgeSvc, cfgSvc, relSvc)
		edgeHandler.RegisterRoutes(mgmt.Group("", middleware.RequireModule("edge")))

		// Devices (always enabled)
		deviceHandler := device.NewHandler(db)
		deviceHandler.RegisterRoutes(mgmt.Group("", middleware.RequireModule("device")))

		// Vehicles
		vehicleHandler := vehicle.NewHandler(db)
		vehicleHandler.RegisterRoutes(mgmt, apiGuard(cfg, "vehicle", "vehicle"))

		// Stats (always enabled)
		statsSvc := service.NewStatsService(db)
		statsHandler := stats.NewHandler(statsSvc)
		statsHandler.RegisterRoutes(mgmt.Group("", middleware.RequireModule("stats")))

		// 追溯（always enabled）
		// 跨越生产/仓库/包装三个模块，所以不挂 moduleGuard：
		// 客户投诉查货时，不该因为某个模块被关掉就查不出结果。
		traceSvc := service.NewTraceService(db)
		trace.NewHandler(traceSvc).RegisterRoutes(mgmt.Group("", middleware.RequireModule("trace")))

		// Admin (always enabled)
		adminHandler := admin.NewHandler(adminSvc, cfg, logPath, archiver, haManager)
		adminHandler.RegisterRoutes(mgmt.Group("", middleware.RequireModule("settings")))

		// 用户与角色管理（always enabled）
		// 不挂在 AdminHandler 里是因为它有自己的角色校验要求，
		// 而 admin 那组是"登录即可用的配置项"。
		userSvc := service.NewUserService(db)
		userHandler := user.NewHandler(userSvc)
		userHandler.RegisterRoutes(mgmt.Group("", middleware.RequireModule("user")))
	}

	// 托管管理端前端。<配置目录>/ui/index.html
	serveUI(r, filepath.Join(config.ConfigDir(), "ui"))

	return r
}
func handleModules(cfg *config.ProjectConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(200, gin.H{"code": 0, "data": cfg.Modules})
	}
}

// visionConfig 把项目配置的 vision 段转成服务配置。
//
// 单独抽出来便于测试：旧实现直接传空结构体，导致 /vision/inspect
// 在任何配置下都返回 disabled，现场配了设备也无法启用。
func visionConfig(cfg *config.ProjectConfig) service.VisionConfig {
	return service.VisionConfig{
		Enabled:  cfg.Vision.Enabled,
		Endpoint: cfg.Vision.Endpoint,
		Timeout:  cfg.Vision.TimeoutSec,
	}
}

func moduleGuard(cfg *config.ProjectConfig, module string, c *gin.Context) {
	if !moduleEnabled(cfg, module) {
		c.AbortWithStatusJSON(403, gin.H{"code": 403, "message": "模块未启用: " + module})
	}
}

// apiGuard 把"模块开关"和"角色权限"合成一个守卫。
//
// 两件事必须都通过：模块关着时接口本来就该 403；
// 模块开着但这个人没有写权限时同样要拦。分开实现是为了让 403 的原因可辨——
// 模块未启用的提示是给实施人员的，角色无权的提示是给操作人员的。
func apiGuard(cfg *config.ProjectConfig, module, permModule string) func(*gin.Context) {
	return func(c *gin.Context) {
		moduleGuard(cfg, module, c)
		if c.IsAborted() {
			return
		}
		middleware.EnforceModule(c, permModule)
	}
}

func moduleEnabled(cfg *config.ProjectConfig, module string) bool {
	switch module {
	case "winding":
		return cfg.Modules.Winding
	case "quality":
		return cfg.Modules.Quality
	case "warehouse":
		return cfg.Modules.Warehouse
	case "packaging":
		return cfg.Modules.Packaging
	case "erp":
		return cfg.Modules.ERP
	case "maintenance":
		return cfg.Modules.Maintenance
	case "vehicle":
		return cfg.Modules.Vehicle
	}
	return false
}
