package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
)

// ERP 同步模式。
const (
	// ModeDisabled 表示不向 ERP 推送任何数据（默认值）
	ModeDisabled = "disabled"
	// ModePushOnly 表示只把数据写到 ERP 的数据库（旧库 fangsi，MySQL 5.7）
	ModePushOnly = "push_only"
	// ModeBidirectional 表示通过 HTTP API 双向同步
	ModeBidirectional = "bidirectional"
)

// ERPConfig 是 ERP 集成配置，对应 configs/erp/integration.yaml。
type ERPConfig struct {
	Mode     string `mapstructure:"mode" yaml:"mode"`
	PushOnly struct {
		Target string `mapstructure:"target" yaml:"target"`
		// User / Password 是 ERP 库的凭据。
		// 特意与 Target 分开：URL 里带密码会被原样打进日志和配置文件的历史里。
		// 支持环境变量展开（见 LoadERPConfig）。
		User       string   `mapstructure:"user" yaml:"user"`
		Password   string   `mapstructure:"password" yaml:"password"`
		Tables     []string `mapstructure:"tables" yaml:"tables"`
		Retry      int      `mapstructure:"retry" yaml:"retry"`
		TimeoutSec int      `mapstructure:"timeout_sec" yaml:"timeout_sec"`
		// IntervalSec 是后台自动推送的间隔（秒），缺省 30。
		IntervalSec int `mapstructure:"interval_sec" yaml:"interval_sec"`
	} `mapstructure:"push_only" yaml:"push_only"`
	Bidirectional struct {
		APIEndpoint string `mapstructure:"api_endpoint" yaml:"api_endpoint"`
		Push        struct {
			Tables  []string `mapstructure:"tables" yaml:"tables"`
			Trigger string   `mapstructure:"trigger" yaml:"trigger"`
		} `mapstructure:"push" yaml:"push"`
		Pull struct {
			Resources   []string `mapstructure:"resources" yaml:"resources"`
			IntervalSec int      `mapstructure:"interval_sec" yaml:"interval_sec"`
		} `mapstructure:"pull" yaml:"pull"`
	} `mapstructure:"bidirectional" yaml:"bidirectional"`
}

// ErrERPNotImplemented 表示当前模式下不具备实际推送能力。
//
// 单独定义是为了让调用方能区分"真的推失败了（网络/对端拒绝）"和
// "这个模式根本没实现"。两者都不该被当成成功。
var ErrERPNotImplemented = errors.New("erp: 该同步模式尚未实现，数据未推送")

// erpExecer 是推送时实际执行 SQL 的最小接口。
//
// *sql.DB 天然满足它；定义一个接口是为了让测试能注入假执行器，
// 在不连真实 ERP 的前提下断言 SQL 文本、参数顺序与超时。
type erpExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// erpPermanentError 标记"重试也不会成功"的失败：配置缺失、映射非法、
// 源记录已删、MySQL 明确拒绝这种数据。这类错误重试多少次都是一样的结果，
// 继续重试只会刷日志、占连接，所以直接置 dead 等人处理。
type erpPermanentError struct{ err error }

func (e *erpPermanentError) Error() string { return e.err.Error() }
func (e *erpPermanentError) Unwrap() error { return e.err }

func permanentf(format string, args ...any) error {
	return &erpPermanentError{err: fmt.Errorf(format, args...)}
}

// 退避参数用常量而不是配置项：现场不需要也不应该调这两个值，
// 多一个配置就多一个配错的机会。
const (
	erpRetryBaseDelay = time.Minute
	erpRetryMaxDelay  = 10 * time.Minute
)

// 暂时失败后的等待时间：1m 起、翻倍、封顶 10m。
// retryCount 是本次失败前的重试次数（0 表示首次失败）。
func erpBackoff(retryCount int) time.Duration {
	d := erpRetryBaseDelay
	for i := 0; i < retryCount && d < erpRetryMaxDelay; i++ {
		d *= 2
	}
	if d > erpRetryMaxDelay {
		d = erpRetryMaxDelay
	}
	return d
}

// isPermanentERPError 判断一次推送失败是否值得重试。
//
// 只白名单"一定不可重试"的情形，其余（网络中断、连接超时、死锁、
// 未识别的错误）一律按暂时失败处理：多试几次的成本远低于把一条
// 本来能成功的记录永久丢弃。重试次数仍受 RetryLimit 约束。
func isPermanentERPError(err error) bool {
	if err == nil {
		return false
	}
	var pe *erpPermanentError
	if errors.As(err, &pe) {
		return true
	}
	// 缺映射等价于"这张表没有推送方案"，重试不会变出映射。
	if errors.Is(err, ErrERPNotImplemented) {
		return true
	}
	// 源记录被删：重读永远找不到。按临时错误重试只会白跑。
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true
	}

	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1044, // 库级权限不足
			1045, // 账号密码错
			1048, // 列不允许 NULL
			1054, // 未知列
			1062, // 唯一键冲突
			1064, // SQL 语法错
			1146, // 表不存在
			1264, // 数值越界
			1364, // 缺省值缺失
			1366, // 值类型不合法
			1406: // 数据超长
			return true
		}
		// 1040 连接数满 / 1205 锁等待超时 / 1213 死锁 / 2002+ 连接类错误
		// 都是暂时性的，交给默认分支。
	}
	return false
}

type ERPService struct {
	db     *gorm.DB
	config ERPConfig
	// mappings 是新系统表 → ERP 表的字段映射，由 main 从 mapping.yaml 载入。
	// 为空时 push_only 会明确失败，而不是把对不上的字段硬塞过去。
	mappings map[string]TableMapping
	// client 可替换，测试时注入 httptest 客户端
	client *http.Client

	// erpConn 是 ERP 库的连接池，惰性创建后复用。
	// 每次推送都 sql.Open 的话，一次批量 50 条就是 50 次 TCP+认证握手。
	dbMu       sync.Mutex
	erpConn    *sql.DB
	testExecer erpExecer

	// processMu 保证同一时刻只有一个推送循环在跑。
	// HTTP 手动触发与后台 worker 若重叠，虽是幂等 upsert，
	// 但会重复占连接、重复写日志，现场排查时更难看清。
	processMu sync.Mutex
}

func NewERPService(db *gorm.DB, cfg ERPConfig) *ERPService {
	s := &ERPService{db: db, config: cfg}
	timeout := time.Duration(cfg.PushOnly.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	s.client = &http.Client{Timeout: timeout}
	return s
}

// SetHTTPClient 替换 HTTP 客户端（测试用）。
func (s *ERPService) SetHTTPClient(c *http.Client) { s.client = c }

// SetExecer 注入执行器（测试用）。
//
// 传 nil 恢复使用真实 ERP 连接池。与 SetHTTPClient 同风格：
// 只给测试开后门，生产路径不经过它。
func (s *ERPService) SetExecer(e erpExecer) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.testExecer = e
}

// Interval 返回后台自动推送间隔，缺省 30s。
func (s *ERPService) Interval() time.Duration {
	if sec := s.config.PushOnly.IntervalSec; sec > 0 {
		return time.Duration(sec) * time.Second
	}
	return 30 * time.Second
}

// Mode 返回当前生效的同步模式。
//
// 空值按 disabled 处理：配置忘了写 mode 时应当"什么都不做"，
// 而不是"假装在同步"。
func (s *ERPService) Mode() string {
	if strings.TrimSpace(s.config.Mode) == "" {
		return ModeDisabled
	}
	return s.config.Mode
}

func (s *ERPService) IsEnabled() bool {
	m := s.Mode()
	return m != "" && m != ModeDisabled
}

// RetryLimit 返回失败重试上限。
//
// 配置没写时给 3：旧实现直接读配置字段，未加载时是 0，
// 而判据是 retry_count < Retry（0 < 0 恒假），重试功能因此完全失效。
func (s *ERPService) RetryLimit() int {
	if s.config.PushOnly.Retry > 0 {
		return s.config.PushOnly.Retry
	}
	return 3
}

func (s *ERPService) EnqueueSync(target string, recordID int64, payload any) error {
	if !s.IsEnabled() {
		return nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("erp: 序列化 %s/%d 失败: %w", target, recordID, err)
	}
	record := &model.ERPSyncQueue{
		Target:    target,
		RecordID:  recordID,
		Payload:   string(data),
		Status:    "pending",
		CreatedAt: time.Now(),
	}
	return s.db.Create(record).Error
}

// QueueStats 按状态汇总队列数量，供管理端 KPI 使用。
//
// 前端原来从 /erp/status 读 total/pending/failed，但该接口只返回 enabled，
// 三个计数恒为 0，和队列里实际堆积的任务对不上。这里一次 GROUP BY 取回，
// 避免前端按页估算（page_size 截断会少算）。
func (s *ERPService) QueueStats() (map[string]int64, error) {
	type row struct {
		Status string
		Count  int64
	}
	var rows []row
	err := s.db.Model(&model.ERPSyncQueue{}).
		Select("status, COUNT(*) AS count").
		Group("status").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	stats := map[string]int64{}
	for _, r := range rows {
		stats[r.Status] = r.Count
	}
	return stats, nil
}

func (s *ERPService) ListQueue(status string, page, pageSize int) ([]model.ERPSyncQueue, int64, error) {
	var items []model.ERPSyncQueue
	var total int64
	q := s.db.Model(&model.ERPSyncQueue{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error
	return items, total, err
}

// RetryFailed 是"重试失败"按钮的手工入口。
//
// 暂时失败沿用原语义：failed 且 retry_count 未到上限的重新排队。
// 另外把 dead 一并复活并清零重试次数——dead 是"人工介入后才该继续"的状态，
// 现场修好 mapping/凭据后点这个按钮，不应该还需要去改数据库。
func (s *ERPService) RetryFailed() (int, error) {
	failed := s.db.Model(&model.ERPSyncQueue{}).
		Where("status = ? AND retry_count < ?", "failed", s.RetryLimit()).
		Updates(map[string]any{"status": "pending", "next_retry_at": nil})
	total := failed.RowsAffected

	dead := s.db.Model(&model.ERPSyncQueue{}).
		Where("status = ?", "dead").
		Updates(map[string]any{
			"status": "pending", "retry_count": 0,
			"next_retry_at": nil, "error_message": "",
		})
	total += dead.RowsAffected

	if failed.Error != nil {
		return int(total), failed.Error
	}
	return int(total), dead.Error
}

// Run 后台消费推送队列，直到 ctx 取消。
//
// 启动先跑一轮（积压不必等第一个 tick），之后每个间隔
// 先复活到期的暂时失败，再处理待推送。
func (s *ERPService) Run(ctx context.Context) {
	if !s.IsEnabled() {
		return
	}
	interval := s.Interval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	logger.L.Infow("erp 后台推送已启动", "mode", s.Mode(), "interval", interval)
	for {
		s.tick()
		select {
		case <-ctx.Done():
			logger.L.Info("erp 后台推送已停止")
			return
		case <-ticker.C:
		}
	}
}

// ProcessQueue 手动触发一轮推送（供 POST /erp/process 使用）。
func (s *ERPService) ProcessQueue() {
	if !s.IsEnabled() {
		return
	}
	s.processMu.Lock()
	defer s.processMu.Unlock()
	s.processPending()
}

// tick 是后台 worker 的一轮：先让到期的暂时失败重新排队，再推送。
func (s *ERPService) tick() {
	s.processMu.Lock()
	defer s.processMu.Unlock()
	// 这里必须用不加锁的 resetRetryDue：sync.Mutex 不可重入，
	// 调 retryDue() 会自己把自己锁死。
	s.resetRetryDue()
	s.processPending()
}

// resetRetryDue 把到期的暂时失败重置为 pending。
//
// 只碰 failed，绝不自动复活 dead：dead 代表"重试也不会成功"，
// 让它自己变回 pending 会把日志和连接反复刷满。
// 调用方必须持有 processMu。
func (s *ERPService) resetRetryDue() (int64, error) {
	now := time.Now()
	res := s.db.Model(&model.ERPSyncQueue{}).
		Where("status = ? AND retry_count < ?", "failed", s.RetryLimit()).
		Where("next_retry_at IS NULL OR next_retry_at <= ?", now).
		Updates(map[string]any{"status": "pending", "next_retry_at": nil})
	return res.RowsAffected, res.Error
}

// retryDue 是 resetRetryDue 的加锁版本，供测试与外部按需调用。
func (s *ERPService) retryDue() (int64, error) {
	s.processMu.Lock()
	defer s.processMu.Unlock()
	return s.resetRetryDue()
}

// processPending 处理当前所有 pending 项。
// 调用方必须持有 processMu。
func (s *ERPService) processPending() {
	var items []model.ERPSyncQueue
	if err := s.db.Where("status = ?", "pending").Order("created_at").Limit(50).
		Find(&items).Error; err != nil {
		logger.L.Errorw("erp: 读取待推送队列失败", "error", err)
		return
	}

	for _, item := range items {
		err := s.pushToERP(item)
		if err != nil {
			s.markFailed(item, err)
			continue
		}
		now := time.Now()
		// 推送成功但状态写失败，同样会重复推送（虽然 upsert 幂等，但会白跑）。
		if uerr := s.db.Model(&item).Updates(map[string]any{
			"status": "sent", "sent_at": now,
			"error_message": "", "next_retry_at": nil,
		}).Error; uerr != nil {
			logger.L.Errorw("erp: 推送成功但标记 sent 失败，该条会重复推送",
				"queue_id", item.ID, "target", item.Target, "error", uerr)
		}
	}
}

// markFailed 按失败原因区分状态：
//   - 不可重试 → dead，retry_count 不再增长，后台永不自动复活
//   - 可重试   → failed，retry_count+1，next_retry_at 按退避顺延
//
// 两者都绝不能标成 sent —— 那等于告诉系统"已经推给 ERP 了"。
func (s *ERPService) markFailed(item model.ERPSyncQueue, err error) {
	updates := map[string]any{"error_message": err.Error()}
	if isPermanentERPError(err) {
		updates["status"] = "dead"
		updates["next_retry_at"] = nil
	} else {
		updates["status"] = "failed"
		updates["retry_count"] = gorm.Expr("retry_count + 1")
		updates["next_retry_at"] = time.Now().Add(erpBackoff(item.RetryCount))
	}
	if uerr := s.db.Model(&item).Updates(updates).Error; uerr != nil {
		// 连"标记失败"都写不进去，这条会一直停在 pending 被反复重推，
		// 必须单独告警，否则 ERP 侧会收到重复数据。
		logger.L.Errorw("erp: 标记失败状态也写入失败，该条会重复推送",
			"queue_id", item.ID, "target", item.Target, "error", uerr)
	}
	logger.L.Warnw("erp sync failed", "status", updates["status"],
		"target", item.Target, "id", item.RecordID, "mode", s.Mode(), "error", err)
}

// pushToERP 执行一次真实推送。
//
// 返回 nil 只代表"对端确认收到了"。任何无法确认的情况都必须返回错误：
//   - 模式未实现（表没有配字段映射，见 erp/mapping.yaml）
//   - 配置缺失（目标地址为空）
//   - 对端返回非 2xx
func (s *ERPService) pushToERP(item model.ERPSyncQueue) error {
	switch s.Mode() {
	case ModePushOnly:
		return s.pushToMySQL(item)
	case ModeBidirectional:
		return s.pushToAPI(item)
	default:
		return permanentf("erp: 未知同步模式 %q", s.config.Mode)
	}
}

// pushToMySQL 通过数据库直连把记录写进 ERP 库（fangsi，MySQL 5.7）。
//
// 为什么不直接把 payload 塞过去：ERP 侧的字段名与语义由对方决定，
// fangsi 的 doffings 有 order_code / paper_tube / specification，
// 新系统根本没有同名字段；trolleys 是"一车两落筒"的扁平结构
// （doffing_1_id / winder_name_2…），与新系统的 doffing_ids JSON 数组完全不同。
// 所以必须走 mapping.yaml 声明的显式映射。
//
// 幂等：用 INSERT ... ON DUPLICATE KEY UPDATE，同一记录重复推送只更新不重复插入。
// 这样边端/队列重试不会在 ERP 侧造出重复行。
func (s *ERPService) pushToMySQL(item model.ERPSyncQueue) error {
	// 先做配置校验：目标缺失、库名缺失、凭据没展开都属于"改配置才能好"，
	// 必须在连库之前报出来，否则会白白重试到上限。
	if err := s.validatePushTarget(); err != nil {
		return err
	}

	m, ok := s.mappings[item.Target]
	if !ok {
		return fmt.Errorf("%w: 表 %q 没有配置字段映射（见 erp/mapping.yaml）",
			ErrERPNotImplemented, item.Target)
	}
	if err := validateMapping(m); err != nil {
		return permanentf("erp: 表 %q 的映射无法保证幂等: %w", item.Target, err)
	}

	view, err := s.buildView(item)
	if err != nil {
		return err
	}
	cols, vals, err := applyMapping(m, view)
	if err != nil {
		// 映射规则写错（from/const 都缺）重试也不会变对。
		return permanentf("%w", err)
	}
	if len(cols) == 0 {
		return permanentf("erp: 表 %q 的映射没有产生任何列", item.Target)
	}

	// 主键值必须非空：空值既不会命中 ON DUPLICATE KEY UPDATE，
	// 又会让 MySQL 走自增或直接报错，两种情况都不是"推成功了"。
	keyIdx := indexOf(cols, m.Key)
	if keyIdx < 0 {
		return permanentf("erp: 表 %q 的主键列 %q 不在插入列中", item.Target, m.Key)
	}
	keyVal := vals[keyIdx]
	if keyVal == nil {
		return permanentf("erp: 表 %q 的主键列 %q 取值为空，无法幂等写入",
			item.Target, m.Key)
	}
	if sv, ok := keyVal.(string); ok && strings.TrimSpace(sv) == "" {
		return permanentf("erp: 表 %q 的主键列 %q 取值为空，无法幂等写入",
			item.Target, m.Key)
	}

	query := buildUpsertSQL(m.Target, m.Key, cols)
	db, err := s.execerFor(strings.TrimSpace(s.config.PushOnly.Target))
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(s.erpTimeoutSec())*time.Second)
	defer cancel()

	if _, err := db.ExecContext(ctx, query, vals...); err != nil {
		return fmt.Errorf("erp: 写入 %s 失败: %w", m.Target, err)
	}
	logger.L.Infow("erp row pushed",
		"table", m.Target, "key", m.Key, "record_id", item.RecordID, "cols", len(cols))
	return nil
}

// indexOf 返回 key 在已排序列名中的下标；不存在时返回 -1。
// 调用前 validateMapping 已保证 key 在 columns 中，正常不会走到 -1。
func indexOf(cols []string, key string) int {
	for i, c := range cols {
		if c == key {
			return i
		}
	}
	return -1
}

// validatePushTarget 校验 push_only 的直连配置。
//
// 错误信息里只提字段名，绝不回显 user/password。
func (s *ERPService) validatePushTarget() error {
	target := strings.TrimSpace(s.config.PushOnly.Target)
	if target == "" {
		return permanentf("erp: 未配置 push_only.target")
	}
	host, _, dbName := parseMySQLTarget(target)
	if host == "" {
		return permanentf("erp: push_only.target 缺少主机名: %q", target)
	}
	if dbName == "" {
		return permanentf("erp: push_only.target 缺少库名（形如 mysql://host:3306/db）: %q", target)
	}
	if isUnexpandedEnv(s.config.PushOnly.User) {
		return permanentf("erp: push_only.user 仍是未展开的 ${...}，请设置对应环境变量")
	}
	if isUnexpandedEnv(s.config.PushOnly.Password) {
		return permanentf("erp: push_only.password 仍是未展开的 ${...}，请设置对应环境变量")
	}
	return nil
}

// isUnexpandedEnv 判断凭据是否还是 "${VAR}" 原文。
// LoadERPConfig 在环境变量缺失时会保持原样，这里据此报配置错误，
// 而不是拿一个叫 "${IGH_ERP_DB_PASSWORD}" 的密码去连库。
func isUnexpandedEnv(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}")
}

// execerFor 返回本次推送使用的执行器：测试注入优先，否则用真实连接池。
func (s *ERPService) execerFor(target string) (erpExecer, error) {
	s.dbMu.Lock()
	tested := s.testExecer
	s.dbMu.Unlock()
	if tested != nil {
		return tested, nil
	}
	return s.erpDB(target)
}

// erpDB 返回复用的 ERP 数据库连接池。
//
// 不能每次推送都 sql.Open：ProcessQueue 一次最多处理 50 条，
// 那样就是 50 次 TCP 握手 + 身份认证，对远程库既慢又浪费。
// 连接池由 database/sql 自己管理，这里只负责惰性创建一次。
func (s *ERPService) erpDB(target string) (*sql.DB, error) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()

	if s.erpConn != nil {
		return s.erpConn, nil
	}
	db, err := sql.Open("mysql", mysqlDSN(target, s.config))
	if err != nil {
		return nil, fmt.Errorf("erp: 打开 ERP 数据库失败: %w", err)
	}
	// 队列是串行处理的，两个连接足够；设上限避免异常时把对端连接数吃满
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	s.erpConn = db
	return db, nil
}

// Close 释放 ERP 连接池（服务退出时调用）。
func (s *ERPService) Close() error {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.erpConn == nil {
		return nil
	}
	err := s.erpConn.Close()
	s.erpConn = nil
	return err
}

// buildUpsertSQL 生成 INSERT ... ON DUPLICATE KEY UPDATE。
//
// 所有列都在 UPDATE 子句里刷新（除主键），这样重试能纠正之前写错的值，
// 而不是"第一次写进去就永远不改"。
func buildUpsertSQL(table, key string, cols []string) string {
	placeholders := make([]string, len(cols))
	updates := make([]string, 0, len(cols))
	for i, c := range cols {
		placeholders[i] = "?"
		if c == key {
			continue
		}
		updates = append(updates, fmt.Sprintf("`%s`=VALUES(`%s`)", c, c))
	}

	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = "`" + c + "`"
	}

	sql := fmt.Sprintf("INSERT INTO `%s` (%s) VALUES (%s)",
		table, strings.Join(quoted, ","), strings.Join(placeholders, ","))
	if len(updates) > 0 {
		sql += " ON DUPLICATE KEY UPDATE " + strings.Join(updates, ",")
	}
	return sql
}

// mysqlDSN 由 target（形如 mysql://10.30.30.144:3306/fangsi）与凭据拼出 DSN。
//
// 凭据单独放在 push_only.user / push_only.password，而不是塞进 URL：
// URL 里带密码会被原样打进日志与配置文件的版本历史。
func mysqlDSN(target string, cfg ERPConfig) string {
	host, port, dbName := parseMySQLTarget(target)
	user := cfg.PushOnly.User
	pass := cfg.PushOnly.Password
	return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?charset=utf8mb4&parseTime=true&loc=Local&timeout=%s",
		user, pass, host, port, dbName, dsnConnectTimeout(cfg.PushOnly.TimeoutSec))
}

// dsnConnectTimeout 是连接阶段的超时：不超过整体推送超时的 5s。
// 连接超时设得比执行超时还长时，一条推送会先在握手阶段耗光预算，
// 后面的查询永远等不到。
func dsnConnectTimeout(timeoutSec int) time.Duration {
	if timeoutSec <= 0 {
		timeoutSec = 10
	}
	d := time.Duration(timeoutSec) * time.Second
	if d > 5*time.Second {
		d = 5 * time.Second
	}
	return d
}

// parseMySQLTarget 解析 mysql://host[:port]/dbname。
//
// 缺端口时用 3306；缺库名时返回空串（由调用方报错），
// 不猜默认库名——连错库比连不上更危险。
func parseMySQLTarget(target string) (host, port, dbName string) {
	rest := target
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	// 去掉可能的查询串
	if i := strings.Index(rest, "?"); i >= 0 {
		rest = rest[:i]
	}
	if i := strings.Index(rest, "/"); i >= 0 {
		dbName = rest[i+1:]
		rest = rest[:i]
	}
	host = rest
	port = "3306"
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		host = rest[:i]
		port = rest[i+1:]
	}
	return host, port, dbName
}

func (s *ERPService) erpTimeoutSec() int {
	if s.config.PushOnly.TimeoutSec > 0 {
		return s.config.PushOnly.TimeoutSec
	}
	return 10
}

// pushToAPI 通过 HTTP 推到 ERP 接口。
//
// 请求形如：POST {api_endpoint}/{target}，body 为记录 JSON。
//
// 注意：这个路径约定是按 configs/erp/integration.yaml 里
// "api_endpoint + push.tables" 的形式推断的，**必须与 ERP 厂商确认**后
// 才能用于生产。对端返回非 2xx 一律当失败。
func (s *ERPService) pushToAPI(item model.ERPSyncQueue) error {
	base := strings.TrimRight(strings.TrimSpace(s.config.Bidirectional.APIEndpoint), "/")
	if base == "" {
		return fmt.Errorf("erp: 未配置 bidirectional.api_endpoint")
	}
	if item.Target == "" {
		return fmt.Errorf("erp: 队列项 %d 缺少目标表名", item.ID)
	}
	if !json.Valid([]byte(item.Payload)) {
		return fmt.Errorf("erp: 队列项 %d 的 payload 不是合法 JSON", item.ID)
	}

	url := base + "/" + item.Target
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader([]byte(item.Payload)))
	if err != nil {
		return fmt.Errorf("erp: 构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("erp: 推送 %s 失败: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("erp: 推送 %s 被拒: HTTP %d", url, resp.StatusCode)
	}
	return nil
}
