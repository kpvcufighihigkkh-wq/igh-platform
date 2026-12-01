package service

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"gorm.io/gorm"
)

// 对外集成 API 的固定契约。
//
// 这些常量是"客户按它写代码"的东西，不能跟着内部实现漂移：
//   - 时间格式固定东八区 +08:00，不带毫秒。客户/ERP 侧的时间解析
//     五花八门，带毫秒与 RFC3339 会让对方多写一套解析分支。
//   - limit 上限 500：一次翻太多页会把中心内存和客户解析都拖慢；
//     200 是正常批量，500 是单次上限。
const (
	IntegrationTimeLayout   = "2006-01-02 15:04:05 -07:00"
	IntegrationDefaultLimit = 200
	IntegrationMaxLimit     = 500
	// IntegrationTrolleyMaxPageSize 是料车快照的页大小上限。
	// 快照要复用 ListTrolleys 的派生逻辑（逐条查丝饼），页太大非常慢。
	IntegrationTrolleyMaxPageSize = 200
)

// integrationZone 固定东八区。不能用 time.Local：现场服务器可能被设成
// UTC 或其他时区，输出格式就会跟着机器漂移，客户对不上账。
var integrationZone = time.FixedZone("+08:00", 8*3600)

// FormatIntegrationTime 把时间统一转成东八区固定格式。
func FormatIntegrationTime(t time.Time) string {
	return t.In(integrationZone).Format(IntegrationTimeLayout)
}

// FormatIntegrationTimePtr 处理可空时间：空值输出 null 而不是零值字符串。
func FormatIntegrationTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := FormatIntegrationTime(*t)
	return &s
}

// ParseIntegrationTime 解析客户传入的 since。
//
// 同时接受接口输出格式与 RFC3339：客户通常直接把上次拿到的
// server_time/updated_at 原样带回来；如果它自己存库后重新格式化成
// RFC3339，也不该因此 400。
func ParseIntegrationTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{IntegrationTimeLayout, time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			// 不带时区的写法按东八区解释，避免服务器在 UTC 时整体偏 8 小时。
			if layout == "2006-01-02 15:04:05" {
				t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, integrationZone)
			}
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("时间格式不支持: %q（期望 %s 或 RFC3339）", s, IntegrationTimeLayout)
}

// IntegrationCursor 是 (watermark, id) 稳定排序的游标。
//
// 只靠时间戳会漏数据：同一秒可能写入多条记录，翻页边界正好落在
// 并列值中间时，下一页会把同一时间戳的数据整体跳过。带上 id 后，
// 排序键唯一，游标严格 ">" 就能做到不重不漏。
type IntegrationCursor struct {
	// Watermark 用 RFC3339Nano(UTC) 编码，避免时区字符串差异导致同一
	// 时刻被当成不同值。
	Watermark string `json:"watermark"`
	ID        int64  `json:"id"`
}

// EncodeIntegrationCursor 生成 base64url(JSON)，对客户不透明。
func EncodeIntegrationCursor(watermark time.Time, id int64) string {
	raw, _ := json.Marshal(IntegrationCursor{
		Watermark: watermark.UTC().Format(time.RFC3339Nano),
		ID:        id,
	})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeIntegrationCursor 解析游标；任何非法输入都必须报错而不是
// 静默退回第一页——静默重头拉会让客户反复处理同一批数据。
func DecodeIntegrationCursor(s string) (IntegrationCursor, error) {
	var c IntegrationCursor
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return c, fmt.Errorf("cursor 不是合法 base64url: %w", err)
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("cursor 不是合法 JSON: %w", err)
	}
	if c.Watermark == "" {
		return c, fmt.Errorf("cursor 缺少 watermark")
	}
	if _, err := time.Parse(time.RFC3339Nano, c.Watermark); err != nil {
		return c, fmt.Errorf("cursor watermark 非法: %w", err)
	}
	return c, nil
}

func (c IntegrationCursor) watermarkTime() (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, c.Watermark)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// NormalizeIntegrationLimit 统一 limit 语义：非正值取默认，超上限钳到上限。
func NormalizeIntegrationLimit(limit int) int {
	if limit <= 0 {
		return IntegrationDefaultLimit
	}
	if limit > IntegrationMaxLimit {
		return IntegrationMaxLimit
	}
	return limit
}

// --- DTO ---
//
// 全部显式定义，不直接序列化 GORM 模型：
//   - 模型的 json tag 会跟着内部重构变（例如加字段、改名），客户接口就断了；
//   - 模型里可能有内部字段（position_detail 等）不该对外；
//   - 业务键（lot_code/line_code/pallet_code）在模型里不存在，必须显式 join。

type IntegrationLotDTO struct {
	Code          string `json:"code"`
	Name          string `json:"name"`
	Specification string `json:"specification"`
	ProductType   string `json:"product_type"`
	Status        string `json:"status"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

type IntegrationDoffingDTO struct {
	// DoffingKey 是 ERP 幂等键：由业务字段确定性拼接，重拉不变。
	DoffingKey string  `json:"doffing_key"`
	LotCode    *string `json:"lot_code"`
	LineCode   *string `json:"line_code"`
	WinderName string  `json:"winder_name"`
	DoffNo     int     `json:"doff_no"`
	EndTime    *string `json:"end_time"`
	// EndTimeSource 说明 doffing_key 用的是 end_time 还是 created_at 兜底，
	// 让客户知道哪些记录的时间键不是真正的落筒完成时刻。
	EndTimeSource string `json:"end_time_source"`
	BobbinCount   int    `json:"bobbin_count"`
}

type IntegrationBobbinDTO struct {
	Code            string   `json:"code"`
	LotCode         *string  `json:"lot_code"`
	DoffingKey      *string  `json:"doffing_key"`
	PlaceInWinder   int      `json:"place_in_winder"`
	Status          string   `json:"status"`
	CurrentPosition string   `json:"current_position"`
	SortingGrade    string   `json:"sorting_grade"`
	WeightGrade     string   `json:"weight_grade"`
	VisionGrade     string   `json:"vision_grade"`
	FinalGrade      string   `json:"final_grade"`
	Weight          *float64 `json:"weight"`
	PalletCode      *string  `json:"pallet_code"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

type IntegrationPalletDTO struct {
	Code         string   `json:"code"`
	LotCode      *string  `json:"lot_code"`
	GradeCode    string   `json:"grade_code"`
	Layers       int      `json:"layers"`
	BobbinCount  int      `json:"bobbin_count"`
	TotalWeight  *float64 `json:"total_weight"`
	Status       string   `json:"status"`
	PalletizerID *int64   `json:"palletizer_id"`
	ProductDate  *string  `json:"product_date"`
	LabelTime    *string  `json:"label_time"`
	CreatedAt    string   `json:"created_at"`
}

// IntegrationTrolleyDTO 是料车快照。total/remain/status 是读时派生，
// 不是历史事件：客户每次拿到的都是"此刻"这一车的状态。
type IntegrationTrolleyDTO struct {
	Number        int     `json:"number"`
	RFID          string  `json:"rfid"`
	LotCode       *string `json:"lot_code"`
	LineCode      *string `json:"line_code"`
	Status        string  `json:"status"`
	TotalBobbins  int     `json:"total_bobbins"`
	RemainBobbins int     `json:"remain_bobbins"`
	LoadingTime   string  `json:"loading_time"`
	CreatedAt     string  `json:"created_at"`
}

// IntegrationPage 是游标分页的统一返回。
type IntegrationPage[T any] struct {
	Items      []T
	NextCursor string
	HasMore    bool
}

// --- 服务 ---

type IntegrationService struct {
	db   *gorm.DB
	prod *ProductionService
}

func NewIntegrationService(db *gorm.DB, _ IntegrationConfig) *IntegrationService {
	return &IntegrationService{db: db, prod: NewProductionService(db)}
}

// applyIntegrationWindow 施加增量边界与稳定排序。
//
// since 含边界（>=）：客户用"上次收到的最大水位"重试时，边界那条
// 必须能再次拿到，否则客户永远确认不了自己是否漏了一条。
// cursor 严格大于（>）：翻页不能重复返回上一页最后一行。
func applyIntegrationWindow(q *gorm.DB, col, idCol string, since *time.Time, cur *IntegrationCursor) (*gorm.DB, error) {
	if cur != nil {
		wm, err := cur.watermarkTime()
		if err != nil {
			return q, err
		}
		q = q.Where("("+col+" > ? OR ("+col+" = ? AND "+idCol+" > ?))", wm, wm, cur.ID)
	} else if since != nil {
		q = q.Where(col+" >= ?", since.UTC())
	}
	return q, nil
}

// pageCursor 用最后一条实际返回的原始行生成 next_cursor。
// 单独取原始行而不是 DTO：DTO 不暴露内部 id，但游标需要它来打破同水位并列。
func pageCursor[T any](rows []T, key func(T) (time.Time, int64)) string {
	if len(rows) == 0 {
		return ""
	}
	wm, id := key(rows[len(rows)-1])
	return EncodeIntegrationCursor(wm, id)
}

type integrationLotRow struct {
	ID            int64
	Code          string
	Name          string
	Specification string
	ProductType   string
	Status        string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (s *IntegrationService) ListLots(since *time.Time, cur *IntegrationCursor, limit int, status string) (IntegrationPage[IntegrationLotDTO], error) {
	var empty IntegrationPage[IntegrationLotDTO]
	limit = NormalizeIntegrationLimit(limit)

	q := s.db.Table("lots").
		Select("id, code, name, specification, product_type, status, created_at, updated_at")
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q, err := applyIntegrationWindow(q, "updated_at", "id", since, cur)
	if err != nil {
		return empty, err
	}

	var rows []integrationLotRow
	if err := q.Order("updated_at ASC, id ASC").Limit(limit + 1).Scan(&rows).Error; err != nil {
		return empty, err
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}

	items := make([]IntegrationLotDTO, 0, len(rows))
	for _, r := range rows {
		items = append(items, IntegrationLotDTO{
			Code:          r.Code,
			Name:          r.Name,
			Specification: r.Specification,
			ProductType:   r.ProductType,
			Status:        r.Status,
			CreatedAt:     FormatIntegrationTime(r.CreatedAt),
			UpdatedAt:     FormatIntegrationTime(r.UpdatedAt),
		})
	}
	// 游标用原始行（含内部 id），DTO 不暴露 id。
	return IntegrationPage[IntegrationLotDTO]{
		Items:      items,
		NextCursor: pageCursor(rows, func(r integrationLotRow) (time.Time, int64) { return r.UpdatedAt, r.ID }),
		HasMore:    hasMore,
	}, nil
}

type integrationDoffingRow struct {
	ID          int64
	WinderName  string
	DoffNo      int
	EndTime     *time.Time
	BobbinCount int
	CreatedAt   time.Time
	LotCode     *string
	LineCode    *string
}

func (s *IntegrationService) ListDoffings(since *time.Time, cur *IntegrationCursor, limit int, lotCode string) (IntegrationPage[IntegrationDoffingDTO], error) {
	var empty IntegrationPage[IntegrationDoffingDTO]
	limit = NormalizeIntegrationLimit(limit)

	q := s.db.Table("doffings AS d").
		Select("d.id, d.winder_name, d.doff_no, d.end_time, d.bobbin_count, d.created_at, " +
			"l.code AS lot_code, pl.code AS line_code").
		Joins("LEFT JOIN lots l ON l.id = d.lot_id").
		Joins("LEFT JOIN production_lines pl ON pl.id = d.line_id")
	if lotCode != "" {
		q = q.Where("l.code = ?", lotCode)
	}
	q, err := applyIntegrationWindow(q, "d.created_at", "d.id", since, cur)
	if err != nil {
		return empty, err
	}

	var rows []integrationDoffingRow
	if err := q.Order("d.created_at ASC, d.id ASC").Limit(limit + 1).Scan(&rows).Error; err != nil {
		return empty, err
	}

	items := make([]IntegrationDoffingDTO, 0, len(rows))
	for _, r := range rows {
		dto := IntegrationDoffingDTO{
			LotCode:     integrationNonNullStr(r.LotCode),
			LineCode:    integrationNonNullStr(r.LineCode),
			WinderName:  r.WinderName,
			DoffNo:      r.DoffNo,
			EndTime:     FormatIntegrationTimePtr(r.EndTime),
			BobbinCount: r.BobbinCount,
		}
		dto.DoffingKey, dto.EndTimeSource = buildDoffingKey(derefStr(r.LotCode), derefStr(r.LineCode),
			r.WinderName, r.DoffNo, r.EndTime, r.CreatedAt)
		items = append(items, dto)
	}

	page := IntegrationPage[IntegrationDoffingDTO]{Items: items}
	if len(rows) > limit {
		page.HasMore = true
		page.Items = items[:limit]
	}
	if len(page.Items) > 0 {
		last := rows[len(page.Items)-1]
		page.NextCursor = EncodeIntegrationCursor(last.CreatedAt, last.ID)
	}
	if page.Items == nil {
		page.Items = []IntegrationDoffingDTO{}
	}
	return page, nil
}

// buildDoffingKey 生成 ERP 幂等键。
//
// 参与拼接的字段与落筒身份一致：批号 + 产线 + 机位 + 落筒号 + 落筒完成时刻。
// 落筒号会循环，没有时刻不唯一；end_time 为空的历史记录用 created_at 兜底，
// 并在 DTO 的 end_time_source 里如实标注，客户可以据此判断是否需要用
// 其他字段做二次校验。
func buildDoffingKey(lotCode, lineCode, winderName string, doffNo int, endTime *time.Time, createdAt time.Time) (string, string) {
	at := createdAt
	source := "created_at"
	if endTime != nil {
		at = *endTime
		source = "end_time"
	}
	// 用竖线分隔：这些字段里不会出现 "|"（批号/线路编码/机位名均为业务编码），
	// 不做转义是为了让客户在 ERP 侧用肉眼也能核对拼接规则。
	key := fmt.Sprintf("%s|%s|%s|%d|%s", lotCode, lineCode, winderName, doffNo, FormatIntegrationTime(at))
	return key, source
}

type integrationBobbinRow struct {
	ID              int64
	Code            string
	LotID           int64
	DoffingID       int64
	PlaceInWinder   int
	Status          string
	CurrentPosition string
	SortingGrade    string
	WeightGrade     string
	VisionGrade     string
	FinalGrade      string
	Weight          *float64
	CreatedAt       time.Time
	UpdatedAt       time.Time
	LotCode         *string
	WinderName      string
	DoffNo          int
	DoffingEndTime  *time.Time
	DoffingCreated  time.Time
	LineCode        *string
}

// ListBobbins 按 updated_at 增量返回丝锭。
//
// 水位字段审计（本批已核对中心侧全部写 bobbins 的路径）：
//   - quality.go（判级/称重/视觉）、production.go（位置/装车）、
//     order.go（打包上垛）全部用 GORM `Updates` 且显式写了 updated_at；
//   - server 侧没有对 bobbins 的 raw SQL UPDATE。
//
// 因此 updated_at 会被真实推进，增量不会漏"状态变化"。
// 若将来新增 raw SQL 更新，必须显式写 updated_at，否则该条变更永远不会被客户拉到。
func (s *IntegrationService) ListBobbins(since *time.Time, cur *IntegrationCursor, limit int, lotCode, status string) (IntegrationPage[IntegrationBobbinDTO], error) {
	var empty IntegrationPage[IntegrationBobbinDTO]
	limit = NormalizeIntegrationLimit(limit)

	q := s.db.Table("bobbins AS b").
		Select("b.id, b.code, b.lot_id, b.doffing_id, b.place_in_winder, b.status, b.current_position, " +
			"b.sorting_grade, b.weight_grade, b.vision_grade, b.final_grade, b.weight, b.created_at, b.updated_at, " +
			"l.code AS lot_code, d.winder_name, d.doff_no, d.end_time AS doffing_end_time, " +
			"d.created_at AS doffing_created, pl.code AS line_code").
		Joins("LEFT JOIN lots l ON l.id = b.lot_id").
		Joins("LEFT JOIN doffings d ON d.id = b.doffing_id").
		Joins("LEFT JOIN production_lines pl ON pl.id = d.line_id")
	if lotCode != "" {
		q = q.Where("l.code = ?", lotCode)
	}
	if status != "" {
		q = q.Where("b.status = ?", status)
	}
	q, err := applyIntegrationWindow(q, "b.updated_at", "b.id", since, cur)
	if err != nil {
		return empty, err
	}

	var rows []integrationBobbinRow
	if err := q.Order("b.updated_at ASC, b.id ASC").Limit(limit + 1).Scan(&rows).Error; err != nil {
		return empty, err
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}

	items := make([]IntegrationBobbinDTO, 0, len(rows))
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		dto := IntegrationBobbinDTO{
			Code:            r.Code,
			LotCode:         integrationNonNullStr(r.LotCode),
			PlaceInWinder:   r.PlaceInWinder,
			Status:          r.Status,
			CurrentPosition: r.CurrentPosition,
			SortingGrade:    r.SortingGrade,
			WeightGrade:     r.WeightGrade,
			VisionGrade:     r.VisionGrade,
			FinalGrade:      r.FinalGrade,
			Weight:          r.Weight,
			CreatedAt:       FormatIntegrationTime(r.CreatedAt),
			UpdatedAt:       FormatIntegrationTime(r.UpdatedAt),
		}
		if r.DoffingID != 0 {
			key, _ := buildDoffingKey(derefStr(r.LotCode), derefStr(r.LineCode),
				r.WinderName, r.DoffNo, r.DoffingEndTime, r.DoffingCreated)
			dto.DoffingKey = integrationNonNullStr(&key)
		}
		items = append(items, dto)
		ids = append(ids, r.ID)
	}

	if err := s.fillPalletCodes(ids, items); err != nil {
		return empty, err
	}

	return IntegrationPage[IntegrationBobbinDTO]{
		Items:      items,
		NextCursor: pageCursor(rows, func(r integrationBobbinRow) (time.Time, int64) { return r.UpdatedAt, r.ID }),
		HasMore:    hasMore,
	}, nil
}

// fillPalletCodes 批量反查"这些锭在哪块栈板上"。
//
// 不能按每锭一条 SQL：一页 500 锭就是 500 次往返，ERP 拉一页要等几十秒。
// 同一锭理论上只属于一垛；若历史数据出现多垛，取最新的一条关联
// （pallet_bobbins.id 最大），至少保证结果确定。
func (s *IntegrationService) fillPalletCodes(bobbinIDs []int64, items []IntegrationBobbinDTO) error {
	if len(bobbinIDs) == 0 {
		return nil
	}
	type palletRow struct {
		BobbinID   int64
		PalletCode string
	}
	var rows []palletRow
	if err := s.db.Table("pallet_bobbins AS pb").
		Select("pb.bobbin_id, p.code AS pallet_code").
		Joins("JOIN pallets p ON p.id = pb.pallet_id").
		Where("pb.bobbin_id IN ?", bobbinIDs).
		Order("pb.bobbin_id ASC, pb.id DESC").
		Scan(&rows).Error; err != nil {
		return err
	}
	byID := make(map[int64]string, len(rows))
	for _, r := range rows {
		if _, exists := byID[r.BobbinID]; !exists {
			byID[r.BobbinID] = r.PalletCode
		}
	}
	for i := range items {
		if code, ok := byID[bobbinIDs[i]]; ok {
			c := code
			items[i].PalletCode = &c
		}
	}
	return nil
}

type integrationPalletRow struct {
	ID           int64
	Code         string
	LotID        int64
	GradeCode    string
	Layers       int
	BobbinCount  int
	TotalWeight  *float64
	Status       string
	PalletizerID *int64
	ProductDate  *time.Time
	LabelTime    *time.Time
	CreatedAt    time.Time
	LotCode      *string
}

func (s *IntegrationService) ListPallets(since *time.Time, cur *IntegrationCursor, limit int, lotCode string) (IntegrationPage[IntegrationPalletDTO], error) {
	var empty IntegrationPage[IntegrationPalletDTO]
	limit = NormalizeIntegrationLimit(limit)

	q := s.db.Table("pallets AS p").
		Select("p.id, p.code, p.lot_id, p.grade_code, p.layers, p.bobbin_count, p.total_weight, " +
			"p.status, p.palletizer_id, p.product_date, p.label_time, p.created_at, l.code AS lot_code").
		Joins("LEFT JOIN lots l ON l.id = p.lot_id")
	if lotCode != "" {
		q = q.Where("l.code = ?", lotCode)
	}
	q, err := applyIntegrationWindow(q, "p.created_at", "p.id", since, cur)
	if err != nil {
		return empty, err
	}

	var rows []integrationPalletRow
	if err := q.Order("p.created_at ASC, p.id ASC").Limit(limit + 1).Scan(&rows).Error; err != nil {
		return empty, err
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}

	items := make([]IntegrationPalletDTO, 0, len(rows))
	for _, r := range rows {
		items = append(items, IntegrationPalletDTO{
			Code:         r.Code,
			LotCode:      integrationNonNullStr(r.LotCode),
			GradeCode:    r.GradeCode,
			Layers:       r.Layers,
			BobbinCount:  r.BobbinCount,
			TotalWeight:  r.TotalWeight,
			Status:       r.Status,
			PalletizerID: r.PalletizerID,
			ProductDate:  FormatIntegrationTimePtr(r.ProductDate),
			LabelTime:    FormatIntegrationTimePtr(r.LabelTime),
			CreatedAt:    FormatIntegrationTime(r.CreatedAt),
		})
	}

	page := IntegrationPage[IntegrationPalletDTO]{Items: items, HasMore: hasMore}
	if len(items) > 0 {
		last := rows[len(items)-1]
		page.NextCursor = EncodeIntegrationCursor(last.CreatedAt, last.ID)
	}
	if page.Items == nil {
		page.Items = []IntegrationPalletDTO{}
	}
	return page, nil
}

// ListTrolleySnapshot 返回料车快照。
//
// 为什么不能像其它资源一样按时间增量：剩余锭数/状态是读时派生的
// （ProductionService.fillTrolleyRemain 按丝饼当前位置实时数），
// 丝饼被取走时 updated_at 变的是 bobbins 不是 trolleys，
// 靠 trolleys.updated_at 永远发现不了"这车还剩几锭"。快照语义必须在
// 文档里如实标注：客户拿到的是此刻的计数，不是历史事件。
func (s *IntegrationService) ListTrolleySnapshot(lotCode string, page, pageSize int) ([]IntegrationTrolleyDTO, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = IntegrationTrolleyMaxPageSize
	}
	if pageSize > IntegrationTrolleyMaxPageSize {
		pageSize = IntegrationTrolleyMaxPageSize
	}

	var lotID int64
	if lotCode != "" {
		if err := s.db.Table("lots").Where("code = ?", lotCode).Pluck("id", &lotID).Error; err != nil {
			return nil, 0, err
		}
		// 批号不存在时被过滤条件筛掉是正确语义：返回空页，而不是全量。
		if lotID == 0 {
			return []IntegrationTrolleyDTO{}, 0, nil
		}
	}

	trolleys, total, err := s.prod.ListTrolleys(lotID, "", page, pageSize)
	if err != nil {
		return nil, 0, err
	}
	lotCodes, lineCodes, err := s.lookupTrolleyCodes(trolleys)
	if err != nil {
		return nil, 0, err
	}

	items := make([]IntegrationTrolleyDTO, 0, len(trolleys))
	for _, t := range trolleys {
		dto := IntegrationTrolleyDTO{
			Number:        t.Number,
			RFID:          t.RFID,
			Status:        t.Status,
			TotalBobbins:  t.TotalBobbins,
			RemainBobbins: t.RemainBobbins,
			LoadingTime:   FormatIntegrationTime(t.LoadingTime),
			CreatedAt:     FormatIntegrationTime(t.CreatedAt),
		}
		if t.LotID != nil {
			if code, ok := lotCodes[*t.LotID]; ok {
				c := code
				dto.LotCode = &c
			}
		}
		if t.LineID != nil {
			if code, ok := lineCodes[*t.LineID]; ok {
				c := code
				dto.LineCode = &c
			}
		}
		items = append(items, dto)
	}
	return items, total, nil
}

// lookupTrolleyCodes 批量查料车涉及的批号与线路编码，避免逐条 SQL。
func (s *IntegrationService) lookupTrolleyCodes(trolleys []model.Trolley) (map[int64]string, map[int64]string, error) {
	lotIDs := make([]int64, 0, len(trolleys))
	lineIDs := make([]int64, 0, len(trolleys))
	seenLot := map[int64]bool{}
	seenLine := map[int64]bool{}
	for _, t := range trolleys {
		if t.LotID != nil && !seenLot[*t.LotID] {
			seenLot[*t.LotID] = true
			lotIDs = append(lotIDs, *t.LotID)
		}
		if t.LineID != nil && !seenLine[*t.LineID] {
			seenLine[*t.LineID] = true
			lineIDs = append(lineIDs, *t.LineID)
		}
	}
	lotCodes := make(map[int64]string, len(lotIDs))
	lineCodes := make(map[int64]string, len(lineIDs))

	if len(lotIDs) > 0 {
		var rows []struct {
			ID   int64
			Code string
		}
		if err := s.db.Table("lots").Select("id, code").Where("id IN ?", lotIDs).Scan(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			lotCodes[r.ID] = r.Code
		}
	}
	if len(lineIDs) > 0 {
		var rows []struct {
			ID   int64
			Code string
		}
		if err := s.db.Table("production_lines").Select("id, code").Where("id IN ?", lineIDs).Scan(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			lineCodes[r.ID] = r.Code
		}
	}
	return lotCodes, lineCodes, nil
}

// integrationNonNullStr 把 join 结果为 NULL 的业务键转成 nil（JSON null）。
// 空串与 NULL 对客户是两种含义：空串像"字段存在但为空"，
// null 才明确表示"没有这条关联"。
func integrationNonNullStr(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
