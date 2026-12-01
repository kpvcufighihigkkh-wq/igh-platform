package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"

	"github.com/igh-platform/igh-platform/internal/server/model"
	sharedmodel "github.com/igh-platform/igh-platform/internal/shared/model"
)

// fakeExecer 记录 ExecContext 的入参，用来断言"生成的 SQL、参数、超时"，
// 不连任何真实数据库。测试里它也充当"执行器被调了几次"的计数器：
// 配置/映射有误时必须是 0。
type fakeExecer struct {
	mu       sync.Mutex
	calls    int
	queries  []string
	args     [][]any
	deadline []time.Time
	err      error
	delay    time.Duration
}

func (f *fakeExecer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	f.mu.Lock()
	f.calls++
	f.queries = append(f.queries, query)
	cp := make([]any, len(args))
	copy(cp, args)
	f.args = append(f.args, cp)
	dl, _ := ctx.Deadline()
	f.deadline = append(f.deadline, dl)
	err := f.err
	delay := f.delay
	f.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	return driver.RowsAffected(1), err
}

func (f *fakeExecer) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// pushOnlyFakeService 构造一个"有真实 mapping、但执行器是假"的 push_only 服务。
func pushOnlyFakeService(t *testing.T, db *gorm.DB, exec erpExecer) *ERPService {
	t.Helper()
	cfg := pushOnlyConfig()
	cfg.PushOnly.Target = "mysql://127.0.0.1:13306/fangsi"
	cfg.PushOnly.User = "erp_user"
	cfg.PushOnly.Password = "erp_pass"
	cfg.PushOnly.TimeoutSec = 7
	cfg.PushOnly.IntervalSec = 1
	svc := NewERPService(db, cfg)
	svc.SetMappings(LoadMappings("../../../configs"))
	svc.SetExecer(exec)
	return svc
}

// seedERPDoffing 造一条带批次/线路的落筒，返回落筒 id。
func seedERPDoffing(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	lot := sharedmodel.Lot{
		Code: "HX-2026-001", OrderCode: "ERP-001",
		Specification: "40D/34F", PaperTubeColor: "白色",
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatalf("seed lot: %v", err)
	}
	line := sharedmodel.ProductionLine{Code: "L01", Name: "卷绕线01"}
	if err := db.Create(&line).Error; err != nil {
		t.Fatalf("seed line: %v", err)
	}
	end := time.Date(2025, 4, 16, 9, 0, 0, 0, time.Local)
	d := sharedmodel.Doffing{
		LineID: line.ID, WinderName: "winder-L01/W1/left",
		DoffNo: 42, LotID: lot.ID, EndTime: &end, BobbinCount: 8,
	}
	if err := db.Create(&d).Error; err != nil {
		t.Fatalf("seed doffing: %v", err)
	}
	return d.ID
}

func enqueueERP(t *testing.T, db *gorm.DB, target string, recordID int64) *model.ERPSyncQueue {
	t.Helper()
	item := &model.ERPSyncQueue{
		Target: target, RecordID: recordID, Payload: `{}`,
		Status: "pending", CreatedAt: time.Now(),
	}
	if err := db.Create(item).Error; err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return item
}

func reloadQueue(t *testing.T, db *gorm.DB, id int64) model.ERPSyncQueue {
	t.Helper()
	var got model.ERPSyncQueue
	if err := db.First(&got, id).Error; err != nil {
		t.Fatalf("reload queue: %v", err)
	}
	return got
}

// TestProcessQueue_PushOnlyUpsert 覆盖正常写入路径。
//
// 断言重点不是"没报错"，而是真正交给数据库的东西：
// INSERT ... ON DUPLICATE KEY UPDATE、参数个数/顺序、主键不进 UPDATE 子句、
// 以及 ctx 上的 deadline 与 timeout_sec 一致。
func TestProcessQueue_PushOnlyUpsert(t *testing.T) {
	db := newMappingTestDB(t)
	exec := &fakeExecer{}
	svc := pushOnlyFakeService(t, db, exec)

	doffingID := seedERPDoffing(t, db)
	item := enqueueERP(t, db, "doffings", doffingID)

	svc.ProcessQueue()

	got := reloadQueue(t, db, item.ID)
	if got.Status != "sent" {
		t.Fatalf("status = %q, want sent（error=%s）", got.Status, got.ErrorMessage)
	}
	if got.SentAt == nil {
		t.Error("sent_at 应写入")
	}
	if got.ErrorMessage != "" {
		t.Errorf("成功后 error_message 应为空，得到 %q", got.ErrorMessage)
	}

	if exec.callCount() != 1 {
		t.Fatalf("执行器调用 %d 次，want 1", exec.callCount())
	}
	query := exec.queries[0]
	if !strings.HasPrefix(query, "INSERT INTO `doffings` (") {
		t.Errorf("SQL 前缀不对: %s", query)
	}
	if !strings.Contains(query, "ON DUPLICATE KEY UPDATE") {
		t.Errorf("缺 ON DUPLICATE KEY UPDATE，重推会插入重复行: %s", query)
	}
	if strings.Contains(query, "`id`=VALUES(`id`)") {
		t.Errorf("主键不该出现在 UPDATE 子句: %s", query)
	}

	mapping := svc.mappings["doffings"]
	args := exec.args[0]
	if len(args) != len(mapping.Columns) {
		t.Errorf("参数个数 = %d, want %d（映射列数）", len(args), len(mapping.Columns))
	}

	// 从 SQL 的列清单反推参数顺序，必须与列名一样是字典序，
	// 且 id 位置上的值就是落筒主键。
	colList := query[strings.Index(query, "(")+1 : strings.Index(query, ")")]
	cols := strings.Split(colList, ",")
	for i := range cols {
		cols[i] = strings.Trim(cols[i], "`")
	}
	if len(cols) != len(args) {
		t.Fatalf("列数 %d 与参数数 %d 不一致", len(cols), len(args))
	}
	for i := 1; i < len(cols); i++ {
		if cols[i-1] >= cols[i] {
			t.Errorf("列名未按字典序排：%v", cols)
			break
		}
	}
	for i, c := range cols {
		switch c {
		case "id":
			if args[i] != int64(doffingID) {
				t.Errorf("id 参数 = %T(%v), want int64(%d)", args[i], args[i], doffingID)
			}
		case "lot_code":
			if args[i] != "HX-2026-001" {
				t.Errorf("lot_code 参数 = %v", args[i])
			}
		case "created":
			if args[i] != "2025-04-16 09:00:00" {
				t.Errorf("created 应取 end_time，得到 %v", args[i])
			}
		}
	}

	// 超时：fake 读到的 deadline 应约等于 timeout_sec（7s）。
	remaining := time.Until(exec.deadline[0])
	if remaining <= 5*time.Second || remaining > 7*time.Second {
		t.Errorf("ctx 剩余超时 = %v, want ≈7s（timeout_sec）", remaining)
	}
}

// TestProcessQueue_PushOnlyUpsertIdempotentQuery 验证同一队列项重推时 SQL 完全一致。
//
// 幂等的最终保证在 ERP 表的主键/唯一索引上，但"每次生成的语句一样"
// 是可以用离线手段证明的前提，也是日志比对的基线。
func TestProcessQueue_PushOnlyUpsertIdempotentQuery(t *testing.T) {
	db := newMappingTestDB(t)
	exec := &fakeExecer{}
	svc := pushOnlyFakeService(t, db, exec)

	doffingID := seedERPDoffing(t, db)
	item := enqueueERP(t, db, "doffings", doffingID)

	svc.ProcessQueue()
	if err := db.Model(item).Updates(map[string]any{"status": "pending"}).Error; err != nil {
		t.Fatalf("重置状态: %v", err)
	}
	svc.ProcessQueue()

	if exec.callCount() != 2 {
		t.Fatalf("执行器调用 %d 次，want 2", exec.callCount())
	}
	if exec.queries[0] != exec.queries[1] {
		t.Errorf("两次 SQL 不一致：\n%s\n%s", exec.queries[0], exec.queries[1])
	}
	if len(exec.args[0]) != len(exec.args[1]) {
		t.Fatalf("两次参数个数不同")
	}
	for i := range exec.args[0] {
		if exec.args[0][i] != exec.args[1][i] {
			t.Errorf("第 %d 个参数不同：%v vs %v", i, exec.args[0][i], exec.args[1][i])
		}
	}
	got := reloadQueue(t, db, item.ID)
	if got.Status != "sent" {
		t.Errorf("重推后 status = %q, want sent", got.Status)
	}
}

// TestProcessQueue_TransientFailureBacksOff 验证可重试失败：failed + 退避 + 到期才复位。
func TestProcessQueue_TransientFailureBacksOff(t *testing.T) {
	db := newMappingTestDB(t)
	exec := &fakeExecer{err: &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"}}
	svc := pushOnlyFakeService(t, db, exec)

	doffingID := seedERPDoffing(t, db)
	item := enqueueERP(t, db, "doffings", doffingID)

	svc.ProcessQueue()

	got := reloadQueue(t, db, item.ID)
	if got.Status != "failed" {
		t.Fatalf("status = %q, want failed（锁等待属于可重试）", got.Status)
	}
	if got.RetryCount != 1 {
		t.Errorf("retry_count = %d, want 1", got.RetryCount)
	}
	if got.SentAt != nil {
		t.Error("失败时 sent_at 必须保持为空")
	}
	if got.NextRetryAt == nil || !got.NextRetryAt.After(time.Now()) {
		t.Errorf("next_retry_at 应在未来，得到 %v", got.NextRetryAt)
	}

	// 未到期：后台 / 手动都不该把它捞回来。
	if n, _ := svc.retryDue(); n != 0 {
		t.Errorf("未到期却复活了 %d 条", n)
	}
	if got = reloadQueue(t, db, item.ID); got.Status != "failed" {
		t.Errorf("未到期时 status = %q, want failed", got.Status)
	}

	// 到期后由 retryDue 复位成 pending。
	past := time.Now().Add(-time.Minute)
	if err := db.Model(&model.ERPSyncQueue{}).Where("id = ?", item.ID).
		Update("next_retry_at", past).Error; err != nil {
		t.Fatalf("调整到期时间: %v", err)
	}
	if n, err := svc.retryDue(); err != nil || n != 1 {
		t.Fatalf("到期复活 n=%d err=%v, want 1", n, err)
	}
	if got = reloadQueue(t, db, item.ID); got.Status != "pending" {
		t.Errorf("到期后 status = %q, want pending", got.Status)
	}

	// 达到重试上限：即使到期也不再自动复活。
	db.Model(&model.ERPSyncQueue{}).Where("id = ?", item.ID).Updates(map[string]any{
		"status": "failed", "retry_count": svc.RetryLimit(), "next_retry_at": past,
	})
	if n, _ := svc.retryDue(); n != 0 {
		t.Errorf("超过上限仍复活 %d 条", n)
	}
	if got = reloadQueue(t, db, item.ID); got.Status != "failed" {
		t.Errorf("超过上限时 status = %q, want failed", got.Status)
	}
}

// TestProcessQueue_TransientErrorsRetryable 验证连接失败/超时/坏连接都按可重试处理。
//
// 不能把"连不上"当成永久失败：对端重启、网络闪断都会自愈，
// 直接置 dead 会让现场在 ERP 恢复后还得逐条人工重试。
func TestProcessQueue_TransientErrorsRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"连接失败", errors.New("dial tcp 10.30.30.144:3306: connect: connection refused")},
		{"执行超时", context.DeadlineExceeded},
		{"坏连接", driver.ErrBadConn},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newMappingTestDB(t)
			exec := &fakeExecer{err: tc.err}
			svc := pushOnlyFakeService(t, db, exec)

			doffingID := seedERPDoffing(t, db)
			item := enqueueERP(t, db, "doffings", doffingID)

			svc.ProcessQueue()

			got := reloadQueue(t, db, item.ID)
			if got.Status != "failed" {
				t.Fatalf("status = %q, want failed（%v 应可重试）", got.Status, tc.err)
			}
			if got.RetryCount != 1 {
				t.Errorf("retry_count = %d, want 1", got.RetryCount)
			}
			if got.NextRetryAt == nil || !got.NextRetryAt.After(time.Now()) {
				t.Errorf("next_retry_at 应在未来，得到 %v", got.NextRetryAt)
			}
		})
	}
}

// TestProcessQueue_PermanentFailureGoesDead 验证不可重试失败直接 dead，且人工能复活。
func TestProcessQueue_PermanentFailureGoesDead(t *testing.T) {
	db := newMappingTestDB(t)
	exec := &fakeExecer{err: &mysql.MySQLError{Number: 1146, Message: "Table 'fangsi.doffings' doesn't exist"}}
	svc := pushOnlyFakeService(t, db, exec)

	doffingID := seedERPDoffing(t, db)
	item := enqueueERP(t, db, "doffings", doffingID)

	svc.ProcessQueue()

	got := reloadQueue(t, db, item.ID)
	if got.Status != "dead" {
		t.Fatalf("status = %q, want dead（表不存在重试无意义）", got.Status)
	}
	if got.SentAt != nil {
		t.Error("失败时 sent_at 必须保持为空")
	}
	if got.ErrorMessage == "" {
		t.Error("error_message 应记录原因")
	}

	// 后台永远不自动复活 dead，即使 next_retry_at 恰好是过去时间。
	past := time.Now().Add(-time.Minute)
	db.Model(&model.ERPSyncQueue{}).Where("id = ?", item.ID).Update("next_retry_at", past)
	if n, _ := svc.retryDue(); n != 0 {
		t.Errorf("retryDue 复活了 %d 条 dead，want 0", n)
	}

	// 人工"重试失败"：dead → pending，retry_count 清零。
	n, err := svc.RetryFailed()
	if err != nil || n != 1 {
		t.Fatalf("RetryFailed n=%d err=%v, want 1", n, err)
	}
	got = reloadQueue(t, db, item.ID)
	if got.Status != "pending" {
		t.Errorf("人工重试后 status = %q, want pending", got.Status)
	}
	if got.RetryCount != 0 {
		t.Errorf("人工重试后 retry_count = %d, want 0", got.RetryCount)
	}
}

// TestPushToMySQL_InvalidConfigDoesNotExec 覆盖"在调用 Exec 之前报错"的各类输入。
func TestPushToMySQL_InvalidConfigDoesNotExec(t *testing.T) {
	validCols := map[string]ColumnRule{
		"id":       {From: "id"},
		"lot_code": {From: "lot.code"},
	}

	cases := []struct {
		name    string
		mapping map[string]TableMapping
		target  string
		user    string
		pass    string
	}{
		{
			name:    "缺少映射",
			mapping: nil,
		},
		{
			name: "key 为空",
			mapping: map[string]TableMapping{"doffings": {
				Target: "doffings", Key: "", Columns: validCols,
			}},
		},
		{
			name: "key 不在 columns 中",
			mapping: map[string]TableMapping{"doffings": {
				Target: "doffings", Key: "nokey", Columns: validCols,
			}},
		},
		{
			name: "主键取值为空",
			mapping: map[string]TableMapping{"doffings": {
				Target: "doffings", Key: "id",
				Columns: map[string]ColumnRule{
					"id":       {From: "missing_field"},
					"lot_code": {From: "lot.code"},
				},
			}},
		},
		{
			name:    "target 缺库名",
			mapping: map[string]TableMapping{"doffings": {Target: "doffings", Key: "id", Columns: validCols}},
			target:  "mysql://127.0.0.1:3306",
		},
		{
			name:    "凭据未展开",
			mapping: map[string]TableMapping{"doffings": {Target: "doffings", Key: "id", Columns: validCols}},
			user:    "${IGH_ERP_DB_USER}",
		},
		{
			name:    "密码未展开",
			mapping: map[string]TableMapping{"doffings": {Target: "doffings", Key: "id", Columns: validCols}},
			pass:    "${IGH_ERP_DB_PASSWORD}",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newMappingTestDB(t)
			exec := &fakeExecer{}
			svc := pushOnlyFakeService(t, db, exec)
			svc.SetMappings(tc.mapping)
			if tc.target != "" {
				svc.config.PushOnly.Target = tc.target
			}
			if tc.user != "" {
				svc.config.PushOnly.User = tc.user
			}
			if tc.pass != "" {
				svc.config.PushOnly.Password = tc.pass
			}

			doffingID := seedERPDoffing(t, db)
			item := enqueueERP(t, db, "doffings", doffingID)

			err := svc.pushToERP(*item)
			if err == nil {
				t.Fatal("非法配置必须返回错误")
			}
			if !isPermanentERPError(err) {
				t.Errorf("应归类为不可重试错误，得到 %v", err)
			}
			if n := exec.callCount(); n != 0 {
				t.Errorf("执行器被调用 %d 次，want 0（应在执行前就失败）", n)
			}
		})
	}
}

// TestProcessQueue_SourceRecordGoneIsDead 验证源记录被删时按永久失败处理。
//
// 推送是"重读最新记录"的语义，记录不存在时重试永远成功不了。
func TestProcessQueue_SourceRecordGoneIsDead(t *testing.T) {
	db := newMappingTestDB(t)
	exec := &fakeExecer{}
	svc := pushOnlyFakeService(t, db, exec)

	item := enqueueERP(t, db, "doffings", 9999)
	if err := svc.pushToERP(*item); err == nil || !isPermanentERPError(err) {
		t.Fatalf("源记录不存在应返回不可重试错误，得到 %v", err)
	}
	svc.ProcessQueue()

	got := reloadQueue(t, db, item.ID)
	if got.Status != "dead" {
		t.Fatalf("status = %q, want dead（source record 不存在）", got.Status)
	}
	if n := exec.callCount(); n != 0 {
		t.Errorf("执行器被调用 %d 次，want 0", n)
	}
}

// TestProcessQueue_SingleFlight 验证并发触发时同一队列项只执行一次。
func TestProcessQueue_SingleFlight(t *testing.T) {
	db := newMappingTestDB(t)
	// 让第一次执行足够慢，制造"第二个 goroutine 正在等锁"的窗口。
	exec := &fakeExecer{delay: 50 * time.Millisecond}
	svc := pushOnlyFakeService(t, db, exec)

	doffingID := seedERPDoffing(t, db)
	enqueueERP(t, db, "doffings", doffingID)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); svc.ProcessQueue() }()
	go func() { defer wg.Done(); svc.ProcessQueue() }()
	wg.Wait()

	if n := exec.callCount(); n != 1 {
		t.Errorf("执行器调用 %d 次，want 1（单飞应拦住重叠触发）", n)
	}
}

// TestPushService_DefaultInterval 验证 interval_sec 缺省 30s。
func TestPushService_DefaultInterval(t *testing.T) {
	svc := NewERPService(nil, ERPConfig{})
	if got := svc.Interval(); got != 30*time.Second {
		t.Errorf("Interval = %v, want 30s", got)
	}
}

// TestRun_RetriesDueAndStops 验证后台循环：启动先跑一轮、先复活到期失败、ctx 取消能退出。
//
// 这条同时守住 tick 里"持锁再调加锁方法"这类自锁死：
// 一旦死锁，下面等 sent 的超时会失败，而不是把测试永久挂住。
func TestRun_RetriesDueAndStops(t *testing.T) {
	db := newMappingTestDB(t)
	exec := &fakeExecer{}
	svc := pushOnlyFakeService(t, db, exec) // IntervalSec = 1

	doffingID := seedERPDoffing(t, db)
	// 造一条"已到期但还停在 failed"的记录，验证 Run 的第一轮会复活它。
	item := enqueueERP(t, db, "doffings", doffingID)
	past := time.Now().Add(-time.Minute)
	db.Model(&model.ERPSyncQueue{}).Where("id = ?", item.ID).Updates(map[string]any{
		"status": "failed", "retry_count": 1, "next_retry_at": past,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); svc.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if reloadQueue(t, db, item.ID).Status == "sent" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := reloadQueue(t, db, item.ID); got.Status != "sent" {
		t.Fatalf("status = %q, want sent（后台循环没推进队列）", got.Status)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run 在 ctx 取消后未退出")
	}
}

// TestRun_DisabledReturnsImmediately 验证 disabled 时后台循环根本不启动。
func TestRun_DisabledReturnsImmediately(t *testing.T) {
	var cfg ERPConfig
	cfg.Mode = ModeDisabled
	svc := NewERPService(nil, cfg)

	done := make(chan struct{})
	go func() { defer close(done); svc.Run(context.Background()) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("disabled 时 Run 应立即返回")
	}
}

// TestPushService_DefaultTimeout 验证 timeout_sec 缺省时 ctx deadline 为 10s。
func TestPushService_DefaultTimeout(t *testing.T) {
	db := newMappingTestDB(t)
	exec := &fakeExecer{}
	svc := pushOnlyFakeService(t, db, exec)
	svc.config.PushOnly.TimeoutSec = 0

	doffingID := seedERPDoffing(t, db)
	item := enqueueERP(t, db, "doffings", doffingID)
	if err := svc.pushToERP(*item); err != nil {
		t.Fatalf(": %v", err)
	}
	remaining := time.Until(exec.deadline[0])
	if remaining <= 9*time.Second || remaining > 10*time.Second {
		t.Errorf("ctx 剩余超时 = %v, want ≈10s（缺省值）", remaining)
	}
}

// TestMappingsSmoke_RepoConfig 用仓库里真实的 mapping.yaml 做冒烟：
// doffings / trolleys 两个视图都能构造，且每列都取得到值。
//
// 这条不碰网络，但它能拦住"改了 mapping.yaml 的路径写错"这类回归。
func TestMappingsSmoke_RepoConfig(t *testing.T) {
	mappings := LoadMappings("../../../configs")
	if len(mappings) == 0 {
		t.Fatal("没载入任何映射，检查 configs/erp/mapping.yaml")
	}
	for _, name := range []string{"doffings", "trolleys"} {
		if _, ok := mappings[name]; !ok {
			t.Fatalf("缺少 %s 的映射", name)
		}
		if err := validateMapping(mappings[name]); err != nil {
			t.Errorf("%s 映射不自洽: %v", name, err)
		}
	}

	db := newMappingTestDB(t)
	svc := NewERPService(db, pushOnlyConfig())

	line := sharedmodel.ProductionLine{Code: "L01", Name: "卷绕线01"}
	db.Create(&line)
	lot := sharedmodel.Lot{Code: "HX-2026-001", OrderCode: "ERP-001",
		Specification: "40D/34F", PaperTubeColor: "白色"}
	db.Create(&lot)
	end := time.Date(2025, 4, 16, 9, 0, 0, 0, time.Local)
	d1 := sharedmodel.Doffing{LineID: line.ID, WinderName: "winder-L01/W1/left",
		DoffNo: 1, LotID: lot.ID, EndTime: &end, BobbinCount: 8}
	d2 := sharedmodel.Doffing{LineID: line.ID, WinderName: "winder-L01/W2/right",
		DoffNo: 2, LotID: lot.ID, EndTime: &end, BobbinCount: 8}
	db.Create(&d1)
	db.Create(&d2)
	trolley := sharedmodel.Trolley{Number: 3, LotID: &lot.ID, LineID: &line.ID,
		DoffingIDs:  `[` + itoa(d1.ID) + `,` + itoa(d2.ID) + `]`,
		LoadingTime: time.Date(2025, 4, 16, 10, 0, 0, 0, time.Local)}
	db.Create(&trolley)

	records := map[string]int64{"doffings": d1.ID, "trolleys": trolley.ID}
	for _, name := range []string{"doffings", "trolleys"} {
		view, err := svc.buildView(model.ERPSyncQueue{Target: name, RecordID: records[name]})
		if err != nil {
			t.Fatalf("%s 视图构造失败: %v", name, err)
		}
		cols, vals, err := applyMapping(mappings[name], view)
		if err != nil {
			t.Fatalf("%s applyMapping: %v", name, err)
		}
		if len(cols) != len(mappings[name].Columns) {
			t.Errorf("%s 列数 = %d, want %d", name, len(cols), len(mappings[name].Columns))
		}
		if len(vals) != len(cols) {
			t.Errorf("%s 值数量与列数不一致", name)
		}
		for i, c := range cols {
			if c == mappings[name].Key && vals[i] == nil {
				t.Errorf("%s 主键 %s 取值为空", name, c)
			}
		}
	}
}
