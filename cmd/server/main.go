package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/api"
	"github.com/igh-platform/igh-platform/internal/server/archive"
	"github.com/igh-platform/igh-platform/internal/server/database"
	"github.com/igh-platform/igh-platform/internal/server/eventbus"
	"github.com/igh-platform/igh-platform/internal/server/ha"
	"github.com/igh-platform/igh-platform/internal/server/service"
	"github.com/igh-platform/igh-platform/internal/server/ws"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
)

func main() {
	configDir := flag.String("config", config.ConfigDir(), "config directory path")
	logLevel := flag.String("log-level", "info", "log level (debug/info/warn/error)")
	flag.Parse()

	logDir := filepath.Join(*configDir, "..", "logs")
	logger.Init2(*logLevel, logDir)

	// --config 与 config.ConfigDir() 原本是两套取值：后者只看 IGH_CONFIG_DIR
	// 环境变量和 exe 所在目录。用 --config 启动时，前端产物、标签模板这些
	// 按 ConfigDir() 定位的资源会去找 bin/configs/...，和实际配置目录对不上。
	// 在这里统一掉，避免每个调用点各写一份回退逻辑。
	if err := os.Setenv("IGH_CONFIG_DIR", *configDir); err != nil {
		log.Fatalf("set config dir: %v", err)
	}

	cfg, err := config.Load(*configDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	logger.L.Infow("starting igh-server",
		"project", cfg.Project.Name,
		"http_port", cfg.Server.HTTPPort,
		"ha_mode", cfg.HA.Mode,
	)

	haManager := ha.NewManager(cfg.HA)

	db, dbPool, err := database.Connect(cfg.Database)
	if err != nil {
		log.Fatalf("connect database: %v", err)
	}
	defer dbPool.Close()
	if err := database.AutoMigrate(db); err != nil {
		log.Fatalf("auto migrate: %v", err)
	}
	database.Seed(db)
	// 模块开关与 HA 配置以库里保存的为准：管理端改过后重启仍生效，
	// 而不是回退配置文件。
	service.LoadModuleOverrides(db, &cfg.Modules)
	service.LoadHAOverrides(db, &cfg.HA)
	logger.L.Info("database connected and migrated")

	// HA 管理器读的是覆盖后的配置：库里的 VIP/对端才是现场最新值。
	// 必须在 LoadHAOverrides 之后创建，否则启动时按 project.yaml 的角色行事。
	haManager = ha.NewManager(cfg.HA)
	go haManager.Start()

	hub := ws.NewHub()
	go hub.Run()

	// ERP 集成是旁路能力：配置 disabled（默认）时 dispatcher 不会入队任何数据。
	// 入队（dispatcher）、后台推送（Run）、查询/重试接口（router）共用同一份
	// 配置与服务实例，否则"入队用 A 配置、推送用 B 配置"这种漂移很难查。
	erpCfg := service.LoadERPConfig(config.ConfigDir())
	erpSvc := service.NewERPService(db, erpCfg)
	// 字段映射由配置驱动：ERP 侧字段名与我们完全不同，写在 mapping.yaml 里，
	// 对方改表结构时只改配置，不用改代码重新发版。
	erpSvc.SetMappings(service.LoadMappings(config.ConfigDir()))

	// ERP 对外只读 API（客户来拉，我们不写客户库）。
	//
	// 必须在启动前把互斥关系校验掉：配置组合错误（集成 + 归档硬删、
	// 集成 + 旧推送）的后果是静默漏数据或双写，运行时告警没人会看。
	integCfg := service.LoadIntegrationConfig(config.ConfigDir())
	if err := service.ValidateStartupGates(service.StartupGateInput{
		IntegrationEnabled: integCfg.Enabled,
		ERPMode:            erpSvc.Mode(),
		ArchiveEnabled:     cfg.Archive.Enabled,
		ArchiveDryRun:      cfg.Archive.Defaults().DryRun,
		LegacyPushEnv:      os.Getenv(service.LegacyPushEnvVar),
	}); err != nil {
		log.Fatalf("启动校验失败: %v", err)
	}
	if integCfg.Enabled {
		// 增量接口依赖 (updated_at,id)/(created_at,id) 复合索引；
		// 只在启用时创建，避免没开通的现场白白在启动时锁表。
		if err := database.EnsureIntegrationIndexes(db); err != nil {
			log.Fatalf("创建集成 API 索引失败: %v", err)
		}
	}

	// 旧推送模式保留代码但已废弃：现场不应该再以为需要写客户库。
	logger.L.Infow("ERP 推送通道已废弃：客户改为主动拉取 /api/v1/integration/v1；"+
		"下一大版本将删除 push 代码", "mode", erpSvc.Mode(), "legacy_env", service.LegacyPushEnvVar)
	if erpSvc.Mode() != service.ModeDisabled {
		logger.L.Warnw("ERP 推送仍在配置中启用，仅作为临时回滚手段，请尽快改为只读拉取",
			"mode", erpSvc.Mode())
	}

	// 后台推送。disabled 时不启动，POST /erp/process 也会在 IsEnabled 处早退，
	// 队列完全不动——现场靠这一条用配置彻底关掉 ERP 集成。
	//
	// 启动闸门已保证 integration.enabled=true 时 mode 必为 disabled，
	// 因此不会出现"新拉取通道开着、旧推送还在跑"的组合。
	if erpSvc.IsEnabled() {
		go erpSvc.Run(context.Background())
	}
	// 退出时释放 ERP 连接池；未启用时是空操作。
	defer erpSvc.Close()

	dispatcher := eventbus.NewDispatcher(db, cfg.Modules, erpSvc, erpCfg.PushTables())

	// 数据归档。
	//
	// 默认关闭（archive.enabled=false）：归档会删数据，首次上线必须先用
	// dry_run 演练，确认"会删什么"符合预期后再显式打开。
	var archiver *archive.Service
	if cfg.Archive.Enabled {
		a := cfg.Archive.Defaults()
		archiver = archive.New(db, a.Dir, archive.DefaultPolicies(a.DoffingDays, a.EventDays, a.ERPDays))
		archiver.DryRun = a.DryRun
		go runArchiveDaily(archiver, a.Hour)
		logger.L.Infow("数据归档已启用",
			"dir", a.Dir, "doffing_days", a.DoffingDays,
			"event_days", a.EventDays, "erp_days", a.ERPDays,
			"hour", a.Hour, "dry_run", a.DryRun)
	} else {
		logger.L.Info("数据归档未启用（archive.enabled=false）")
	}

	router := api.NewRouter(cfg, hub, db, dbPool, dispatcher, haManager, erpSvc, archiver, integCfg)
	addr := fmt.Sprintf(":%d", cfg.Server.HTTPPort)
	if err := router.Run(addr); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}

// runArchiveDaily 每天在指定小时执行一次归档。
//
// 用"睡到下一个整点"而不是 time.Ticker(24h)：ticker 会随进程启动时间漂移，
// 重启几次之后就跑到白天去了，而归档删除会短暂持锁，必须固定在夜间。
func runArchiveDaily(svc *archive.Service, hour int) {
	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		time.Sleep(time.Until(next))

		logger.L.Infow("开始每日归档", "dry_run", svc.DryRun)
		for _, r := range svc.Run(context.Background()) {
			if r.Err != "" {
				logger.L.Errorw("归档失败", "table", r.Table, "error", r.Err)
			}
		}
	}
}
