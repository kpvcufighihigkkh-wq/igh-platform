package sync

import (
	"time"

	"github.com/igh-platform/igh-platform/internal/edge/handler"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/edge/plugin"
	"github.com/igh-platform/igh-platform/internal/edge/queue"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
)

// CommandHandler handles a built-in engine command and returns ack status and message.
type CommandHandler func(cmd types.Command) (status string, msg string)

// ConfigApplier receives new business config from the server.
type ConfigApplier interface {
	Apply(version string, cfg map[string]any) error
	Version() string
}

// UpdateNotifier receives OTA version notifications from heartbeat.
type UpdateNotifier interface {
	NotifyNewVersion(targetVer, downloadURL, checksum string)
}

type Engine struct {
	transport *handler.Transport
	outbound  *Outbound
	inbound   *Inbound
	// outbox 是手工业务操作上行通道（判级/称重/装车/仓库），
	// 与 PLC 事件队列并行、互不复用。
	outbox          *outbox.Flusher
	queue           *queue.Queue
	cfg             config.EdgeSection
	plugin          plugin.StationPlugin
	version         string
	online          bool
	stopCh          chan struct{}
	startedAt       time.Time
	lastSync        time.Time
	syncCount       int64
	uploadCount     int64
	builtinHandlers map[string]CommandHandler
	configApplier   ConfigApplier
	updateNotifier  UpdateNotifier

	// flushOps / flushEvents 是心跳上行的两个通道，可注入以便测试断言顺序。
	// 生产装配为 outbox.Flush / outbound.Flush，测试里换成记录调用顺序的桩。
	flushOps    func() (int, error)
	flushEvents func() int
}

func NewEngine(cfg *config.EdgeConfig, db *gorm.DB, p plugin.StationPlugin, version string) *Engine {
	transport := handler.NewTransport(cfg)
	q := queue.New(db)
	outbound := NewOutbound(transport, q)
	inbound := NewInbound(transport, db, p.SyncSpec())

	e := &Engine{
		transport:       transport,
		outbound:        outbound,
		inbound:         inbound,
		outbox:          outbox.NewFlusher(db, transport, cfg.Edge.ID),
		queue:           q,
		cfg:             cfg.Edge,
		plugin:          p,
		version:         version,
		stopCh:          make(chan struct{}),
		builtinHandlers: make(map[string]CommandHandler),
	}
	// 注入而不是在 Start 里内联调用：顺序本身是业务约束，要能被测试断言。
	e.flushOps = e.outbox.Flush
	e.flushEvents = e.outbound.Flush
	return e
}

func (e *Engine) SetConfigApplier(ca ConfigApplier)            { e.configApplier = ca }
func (e *Engine) SetUpdateNotifier(un UpdateNotifier)          { e.updateNotifier = un }
func (e *Engine) RegisterCommand(typ string, h CommandHandler) { e.builtinHandlers[typ] = h }

func (e *Engine) Queue() *queue.Queue { return e.queue }
func (e *Engine) Online() bool        { return e.online }

// Outbox 暴露手工操作上行通道，供 /edge/outbox/status 查询积压。
func (e *Engine) Outbox() *outbox.Flusher { return e.outbox }

func (e *Engine) Stats() map[string]any {
	s := map[string]any{
		"online":       e.online,
		"queue_depth":  e.queue.Depth(),
		"sync_count":   e.syncCount,
		"upload_count": e.uploadCount,
	}
	if !e.startedAt.IsZero() {
		s["uptime_sec"] = int64(time.Since(e.startedAt).Seconds())
		s["started_at"] = e.startedAt.Format(time.RFC3339)
	}
	if !e.lastSync.IsZero() {
		s["last_sync"] = e.lastSync.Format(time.RFC3339)
		s["last_sync_ago_sec"] = int64(time.Since(e.lastSync).Seconds())
	}
	return s
}

func (e *Engine) Start() {
	e.tryRegister()

	heartbeatInterval := time.Duration(e.cfg.Server.HeartbeatSec) * time.Second
	syncInterval := time.Duration(e.cfg.Server.SyncIntervalSec) * time.Second

	heartbeatTicker := time.NewTicker(heartbeatInterval)
	syncTicker := time.NewTicker(syncInterval)
	defer heartbeatTicker.Stop()
	defer syncTicker.Stop()

	e.startedAt = time.Now()
	logger.L.Infow("sync engine started",
		"heartbeat_sec", e.cfg.Server.HeartbeatSec,
		"sync_sec", e.cfg.Server.SyncIntervalSec,
	)

	for {
		select {
		case <-heartbeatTicker.C:
			e.doHeartbeat()
			// 手工操作先于 PLC 事件上行：落垛事件要按包装单业务编码解析，
			// 建单 op 在同一批心跳里必须先生效，否则中心会把垛记成无归属。
			e.flushOnce()
		case <-syncTicker.C:
			if e.online {
				e.inbound.Pull()
				e.lastSync = time.Now()
				e.syncCount++
			}
		case <-e.stopCh:
			logger.L.Info("sync engine stopped")
			return
		}
	}
}

// flushOnce 按固定顺序上行一次：先手工操作（outbox），再 PLC 事件（outbound）。
//
// 顺序不可交换：落垛事件按包装单业务编码解析，建单/开始 op 必须先生效，
// 否则同一批里中心查不到单，会把垛记成无归属。outbox 失败不阻断事件上行
// ——两条通道独立，一条积压不能把 PLC 事件一起堵住。
func (e *Engine) flushOnce() {
	if e.flushOps != nil {
		if _, err := e.flushOps(); err != nil {
			logger.L.Warnw("outbox flush failed", "error", err)
		}
	}
	if e.flushEvents != nil {
		e.uploadCount += int64(e.flushEvents())
	}
}

func (e *Engine) Stop() {
	close(e.stopCh)
}

func (e *Engine) EnqueueEvent(event types.EdgeEvent) {
	event.EdgeID = e.transport.EdgeID()
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	e.queue.Enqueue(event)
}

func (e *Engine) tryRegister() {
	err := e.transport.Register(e.cfg.Type, e.version)
	e.online = err == nil
	if e.online {
		logger.L.Info("registered with server")
	} else {
		logger.L.Warn("server unreachable, starting in offline mode")
	}
}

func (e *Engine) doHeartbeat() {
	var plcStatus map[string]types.PLCStatus
	var uptimeSec int64
	if !e.startedAt.IsZero() {
		uptimeSec = int64(time.Since(e.startedAt).Seconds())
	}

	var configVersion string
	if e.configApplier != nil {
		configVersion = e.configApplier.Version()
	}

	resp, err := e.transport.Heartbeat(types.HeartbeatRequest{
		PLCStatus:     plcStatus,
		QueueDepth:    e.queue.Depth(),
		UptimeSec:     uptimeSec,
		Version:       e.version,
		ConfigVersion: configVersion,
	})
	wasOnline := e.online
	e.online = err == nil

	if !wasOnline && e.online {
		logger.L.Info("server connection restored")
		e.tryRegister()
		go e.inbound.Pull()
	} else if wasOnline && !e.online {
		logger.L.Warn("server connection lost, entering offline mode")
	}

	if resp == nil {
		return
	}

	e.processCommands(resp.Commands)
	e.processConfig(resp.ConfigVersion, resp.Config, configVersion)
	e.processUpdate(resp.TargetVersion, resp.DownloadURL, resp.Checksum)
}

func (e *Engine) processCommands(cmds []types.Command) {
	for _, cmd := range cmds {
		var ackStatus, ackMsg string
		if h, ok := e.builtinHandlers[cmd.Type]; ok {
			ackStatus, ackMsg = h(cmd)
		} else {
			if err := e.plugin.OnCommand(cmd); err != nil {
				ackStatus, ackMsg = "failed", err.Error()
			} else {
				ackStatus, ackMsg = "acked", ""
			}
		}
		go func(id, s, m string) {
			if err := e.transport.AckCommand(id, s, m); err != nil {
				logger.L.Warnw("ack command failed", "id", id, "error", err)
			}
		}(cmd.ID, ackStatus, ackMsg)
	}
}

func (e *Engine) processConfig(serverVersion string, serverConfig map[string]any, localVersion string) {
	if e.configApplier == nil || serverVersion == "" {
		return
	}
	if serverVersion == localVersion {
		return
	}
	if serverConfig == nil {
		return
	}
	if err := e.configApplier.Apply(serverVersion, serverConfig); err != nil {
		logger.L.Warnw("apply config failed", "version", serverVersion, "error", err)
	} else {
		logger.L.Infow("config updated", "version", serverVersion)
	}
}

func (e *Engine) processUpdate(targetVersion, downloadURL, checksum string) {
	if e.updateNotifier == nil || targetVersion == "" {
		return
	}
	if targetVersion == e.version {
		return
	}
	e.updateNotifier.NotifyNewVersion(targetVersion, downloadURL, checksum)
}
