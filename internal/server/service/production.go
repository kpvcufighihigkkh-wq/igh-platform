package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/igh-platform/igh-platform/internal/server/model"
	"github.com/igh-platform/igh-platform/internal/shared/bobbincode"
	"github.com/igh-platform/igh-platform/internal/shared/geometry"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ProductionService struct {
	db *gorm.DB
	// geom 提供现场可配的几何表（装载位置查表）。
	// 允许为 nil：未接入几何表时退化为"只记录台车，不算容器位置"。
	geom *SiteGeometry
}

func NewProductionService(db *gorm.DB) *ProductionService {
	return &ProductionService{db: db}
}

// SetGeometry 注入几何表提供方。
func (s *ProductionService) SetGeometry(g *SiteGeometry) {
	s.geom = g
}

// --- Lots ---

type CreateLotRequest struct {
	Lot         model.Lot             `json:"lot"`
	Weights     []model.LotWeight     `json:"weights"`
	GradeRanges []model.LotGradeRange `json:"grade_ranges"`
}

func (s *ProductionService) ListLots(status string, page, pageSize int) ([]model.Lot, int64, error) {
	var lots []model.Lot
	var total int64
	q := s.db.Model(&model.Lot{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&lots).Error
	return lots, total, err
}

func (s *ProductionService) GetLot(id int64) (*model.Lot, error) {
	var lot model.Lot
	err := s.db.Preload("Weights").Preload("GradeRanges").First(&lot, id).Error
	return &lot, err
}

func (s *ProductionService) CreateLot(req *CreateLotRequest) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&req.Lot).Error; err != nil {
			return err
		}
		for i := range req.Weights {
			req.Weights[i].LotID = req.Lot.ID
		}
		for i := range req.GradeRanges {
			req.GradeRanges[i].LotID = req.Lot.ID
		}
		if len(req.Weights) > 0 {
			if err := tx.Create(&req.Weights).Error; err != nil {
				return err
			}
		}
		if len(req.GradeRanges) > 0 {
			if err := tx.Create(&req.GradeRanges).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *ProductionService) UpdateLot(req *CreateLotRequest) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&req.Lot).Error; err != nil {
			return err
		}
		// 删除旧明细的错误必须检查：在事务里被吞掉，
		// 结果是旧重量区间还在、新的一批又插进来，同一批次出现两套互斥的区间。
		if err := tx.Where("lot_id = ?", req.Lot.ID).Delete(&model.LotWeight{}).Error; err != nil {
			return fmt.Errorf("清除旧重量区间失败: %w", err)
		}
		if err := tx.Where("lot_id = ?", req.Lot.ID).Delete(&model.LotGradeRange{}).Error; err != nil {
			return fmt.Errorf("清除旧等级区间失败: %w", err)
		}
		for i := range req.Weights {
			req.Weights[i].ID = 0
			req.Weights[i].LotID = req.Lot.ID
		}
		for i := range req.GradeRanges {
			req.GradeRanges[i].ID = 0
			req.GradeRanges[i].LotID = req.Lot.ID
		}
		if len(req.Weights) > 0 {
			if err := tx.Create(&req.Weights).Error; err != nil {
				return err
			}
		}
		if len(req.GradeRanges) > 0 {
			if err := tx.Create(&req.GradeRanges).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *ProductionService) EndLot(id int64) error {
	return s.db.Model(&model.Lot{}).Where("id = ?", id).Updates(map[string]any{
		"end_lot": true, "status": "completed", "updated_at": time.Now(),
	}).Error
}

func (s *ProductionService) TogglePackingLock(id int64) error {
	return s.db.Exec("UPDATE lots SET packing_lock = NOT packing_lock, updated_at = ? WHERE id = ?", time.Now(), id).Error
}

// --- Doffings ---

func (s *ProductionService) ListDoffings(lotID int64, page, pageSize int) ([]model.Doffing, int64, error) {
	var doffings []model.Doffing
	var total int64
	q := s.db.Model(&model.Doffing{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&doffings).Error
	return doffings, total, err
}

// ProcessDoffing 写入一次落筒及其全部锭。
//
// 幂等：唯一键 (line_id, winder_name, doff_no, lot_id) 对应旧库的
// doffings_un，边端重传同一条事件时直接返回已有记录，不重复插锭。
//
// created 表示本次是否真的新建了落筒：重传命中已有记录时为 false。
// 设备运行圈数必须按这个标志累计，否则同一条事件重传会把圈数刷高。
func (s *ProductionService) ProcessDoffing(lineID, lotID int64, winderName string, doffNo, bobbinCount int, endTime time.Time) (*model.Doffing, bool, error) {
	doffing := &model.Doffing{
		LineID:      lineID,
		WinderName:  winderName,
		DoffNo:      doffNo,
		LotID:       lotID,
		EndTime:     &endTime,
		BobbinCount: bobbinCount,
	}

	// 丝锭编码要用批号而不是 lot_id：编码是给人和扫码枪看的，
	// 印在标签上的必须是现场认识的批号。
	//
	// 这里同时把批次状态读出来做准入：结批后同批号的落筒事件仍在网络上
	// 传来时（边端缓存、重放），继续入库会让产量与实物、报表长期对不上。
	var lot model.Lot
	if err := s.db.Select("id", "code", "status", "end_lot").First(&lot, lotID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, fmt.Errorf("批次不存在（lot_id=%d）", lotID)
		}
		return nil, false, fmt.Errorf("查询批次失败（lot_id=%d）: %w", lotID, err)
	}
	if lot.EndLot || lot.Status == "completed" {
		return nil, false, fmt.Errorf("批次 %s 已结批，拒绝新落筒", lot.Code)
	}
	lotCode := lot.Code
	// 产线编码同理，而且是唯一性的一部分：批号不隐含产线，
	// 同一批次可以并行在多条线上生产，两边机位号都从 1 开始。
	var lineCode string
	if err := s.db.Model(&model.ProductionLine{}).Where("id = ?", lineID).
		Pluck("code", &lineCode).Error; err != nil {
		return nil, false, fmt.Errorf("查询产线编码失败（line_id=%d）: %w", lineID, err)
	}
	ident, err := bobbincode.ParseWinderName(winderName)
	if err != nil {
		return nil, false, err
	}

	created := false
	err = s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(doffing)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// 已存在：读回原记录，并跳过锭的创建。
			//
			// 条件必须与 uk_doffing 完全一致（含 end_time）：
			// 少一个字段就可能读到**另一次**落筒——落筒号会循环，
			// 同一 (产线,机位,落筒号,批次) 在不同时刻是不同落筒。
			var existing model.Doffing
			if err := tx.Where("line_id = ? AND winder_name = ? AND doff_no = ? AND lot_id = ? AND end_time = ?",
				lineID, winderName, doffNo, lotID, endTime).First(&existing).Error; err != nil {
				return err
			}
			*doffing = existing
			return nil
		}
		created = true
		// Create bobbins for this doffing
		for i := 1; i <= bobbinCount; i++ {
			// 编码里带落筒时刻：落筒号会循环，只靠它无法区分
			// 循环前后的两次落筒。详见 bobbincode.Build 的说明。
			code, err := bobbincode.Build(lotCode, lineCode, ident.Winder, ident.Side, doffNo, i, endTime)
			if err != nil {
				return fmt.Errorf("生成丝锭编码失败（落筒 %s #%d 锭位 %d）: %w",
					winderName, doffNo, i, err)
			}
			bobbin := &model.Bobbin{
				Code:            code,
				DoffingID:       doffing.ID,
				PlaceInWinder:   i,
				LotID:           lotID,
				Status:          "in_process",
				CurrentPosition: "winder",
			}
			if err := tx.Create(bobbin).Error; err != nil {
				return err
			}
		}
		return nil
	})

	return doffing, created, err
}

// --- Bobbins ---

func (s *ProductionService) ListBobbins(lotID int64, status, grade string, page, pageSize int) ([]model.Bobbin, int64, error) {
	var bobbins []model.Bobbin
	var total int64
	q := s.db.Model(&model.Bobbin{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	// grade 按最终等级过滤：分拣/包装工位按等级分流取锭（降等 A/B/C 分区）。
	if grade != "" {
		q = q.Where("final_grade = ?", grade)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&bobbins).Error
	return bobbins, total, err
}

func (s *ProductionService) GetBobbin(id int64) (*model.Bobbin, error) {
	var bobbin model.Bobbin
	err := s.db.First(&bobbin, id).Error
	return &bobbin, err
}

// GetBobbinByCode 按业务编码查丝锭。
//
// 编码是现场唯一可读的标识（印在丝锭标签上），客户投诉时拿到的就是它。
// 注意用 First 而不是兜底的 Find：查不到必须返回 ErrRecordNotFound，
// 让调用方回 404，而不是返回一个零值丝锭让人误以为查到了。
func (s *ProductionService) GetBobbinByCode(code string) (*model.Bobbin, error) {
	var bobbin model.Bobbin
	err := s.db.Where("code = ?", code).First(&bobbin).Error
	return &bobbin, err
}

func (s *ProductionService) UpdateBobbinPosition(id int64, position string, detail map[string]any) error {
	detailJSON, _ := json.Marshal(detail)
	return s.db.Model(&model.Bobbin{}).Where("id = ?", id).Updates(map[string]any{
		"current_position": position,
		"position_detail":  detailJSON,
		"updated_at":       time.Now(),
	}).Error
}

// --- Trolleys ---

func (s *ProductionService) ListTrolleys(lotID int64, status string, page, pageSize int) ([]model.Trolley, int64, error) {
	var trolleys []model.Trolley
	var total int64
	q := s.db.Model(&model.Trolley{})
	if lotID > 0 {
		q = q.Where("lot_id = ?", lotID)
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)
	err := q.Order("created_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&trolleys).Error
	if err != nil {
		return trolleys, total, err
	}
	if err := s.fillTrolleyRemain(trolleys); err != nil {
		// 派生失败不该让整页 500：列表本身是有用的，
		// 只是剩余数暂不可知。返回 0 并记日志，前端会显示成 0 锭。
		logger.L.Warnw("fill trolley remain failed", "error", err)
	}
	return trolleys, total, nil
}

// fillTrolleyRemain 为一批丝车计算"应载锭数 / 剩余锭数"。
//
// 一次性把涉及的丝饼全查出来再在内存里分组，避免每辆车一条 SQL。
// 判断"还在车上"的依据是 current_position='trolley' 且 position_detail.trolley_id
// 指向本车——丝饼被外检取走时 position 会变 sorting，被包走时变 pallet，
// 所以不用额外维护计数器。
func (s *ProductionService) fillTrolleyRemain(trolleys []model.Trolley) error {
	if len(trolleys) == 0 {
		return nil
	}

	// 收集每辆车承载的落筒 ID
	doffingsByTrolley := make(map[int64][]int64, len(trolleys))
	doffSet := make(map[int64]struct{})
	for _, t := range trolleys {
		var ids []int64
		if t.DoffingIDs != "" {
			if err := json.Unmarshal([]byte(t.DoffingIDs), &ids); err != nil {
				continue
			}
		}
		doffingsByTrolley[t.ID] = ids
		for _, id := range ids {
			doffSet[id] = struct{}{}
		}
	}
	if len(doffSet) == 0 {
		return nil
	}

	allDoffings := make([]int64, 0, len(doffSet))
	for id := range doffSet {
		allDoffings = append(allDoffings, id)
	}

	// 应载锭数：各落筒的 bobbin_count 之和
	type doffRow struct {
		ID          int64
		BobbinCount int
	}
	var rows []doffRow
	if err := s.db.Model(&model.Doffing{}).
		Select("id, bobbin_count").
		Where("id IN ?", allDoffings).
		Scan(&rows).Error; err != nil {
		return err
	}
	countByDoffing := make(map[int64]int, len(rows))
	for _, r := range rows {
		countByDoffing[r.ID] = r.BobbinCount
	}

	// 剩余锭数：按落筒查仍在车上的丝饼，再用 position_detail 归到具体车
	var bobbins []model.Bobbin
	if err := s.db.Model(&model.Bobbin{}).
		Select("id, doffing_id, position_detail").
		Where("doffing_id IN ? AND current_position = ?", allDoffings, "trolley").
		Find(&bobbins).Error; err != nil {
		return err
	}
	remainByTrolley := make(map[int64]int, len(trolleys))
	for _, b := range bobbins {
		var detail struct {
			TrolleyID int64 `json:"trolley_id"`
		}
		if len(b.PositionDetail) > 0 {
			_ = json.Unmarshal(b.PositionDetail, &detail)
		}
		if detail.TrolleyID != 0 {
			remainByTrolley[detail.TrolleyID]++
		}
	}

	for i := range trolleys {
		t := &trolleys[i]
		var should int
		for _, id := range doffingsByTrolley[t.ID] {
			should += countByDoffing[id]
		}
		t.TotalBobbins = should
		t.RemainBobbins = remainByTrolley[t.ID]

		// 用剩余数覆盖落库时的静态状态：装载时写的 loaded 只代表
		// "这车曾经装过"，不代表此刻是否还有锭。库里的列保留不动，
		// 接口层给的是实时状态，前端读到的才是真的。
		switch {
		case should > 0 && t.RemainBobbins == 0:
			t.Status = "empty"
		case should > 0 && t.RemainBobbins >= should:
			t.Status = "full"
		case t.RemainBobbins > 0:
			t.Status = "partial"
		}
	}
	return nil
}

// ErrTrolleyIdentityConflict 表示车号与 RFID 指向了不同的车。
//
// 同车号二次装车允许叠加（见 LoadTrolley）；但两个身份字段互相矛盾时
// 无法判断以谁为准——硬并会把两辆车的装卸事实混到一辆上，只能交人工核对。
var ErrTrolleyIdentityConflict = errors.New("车号与 RFID 指向不同的料车")

// ErrTrolleyNoBobbins 表示提交的落筒没有"在卷绕机上待装"的丝饼。
//
// 页面可能整批提交最近若干条落纱，其中已装过车的落筒没有可装锭；
// 只剩这类落筒时不得凭空建一辆空车或把历史落筒再记一次。
var ErrTrolleyNoBobbins = errors.New("这些落筒没有可装的丝饼（可能已装过车或尚未同步）")

// LoadTrolley 装载一车：记录台车，并把锭的位置更新为"在台车上的哪个位置"。
//
// edgeCode 用于取该边端当前生效的装载位置查表；lineID 用于取线路的装载模式。
// 位置计算规则与旧系统一致（load_bobbins + calc_place）：
//
//	calc_place(锭在卷绕机上的位置, 'A'|'B', 装载模式)
//
// 其中 A/B 由同一车两个落筒的顺序决定：先落筒 → A，后落筒 → B。
//
// 位置写进 position_detail（JSON），不新增表字段：
//
//	{"trolley_id": 3, "place": 15}
//
// 查表失败时仍然完成装载，只是不写 place，并把问题记进日志——
// 一车没装上比位置算错要好处理得多。
//
// 同一辆车会被反复装：现场一趟装不完、卸完再装同批货都是常态。
// 因此按车号（或 RFID）并入已有车：落筒取并集、刷新装载时间，
// 不再建第二行——否则"这辆车现在装了什么"要看多行才能拼出来。
func (s *ProductionService) LoadTrolley(edgeCode string, number int, rfid string, lotID, lineID int64, doffingIDs []int64) (*model.Trolley, error) {

	// 装载位置查表 + 线路装载模式
	var seq *geometry.LoadingSequences
	pattern := s.loadingPattern(lineID)
	switch {
	case s.geom == nil:
		logger.L.Warnw("load trolley: geometry not wired, skip place", "line_id", lineID)
	case edgeCode == "":
		logger.L.Warnw("load trolley: empty edge code, skip place", "line_id", lineID)
	case pattern == "":
		logger.L.Warnw("load trolley: line has no loading_pattern, skip place",
			"line_id", lineID, "edge", edgeCode)
	default:
		var err error
		seq, err = s.geom.LoadingSequences(edgeCode)
		if err != nil {
			logger.L.Warnw("load trolley: load geometry failed", "edge", edgeCode, "error", err)
		}
		if seq == nil {
			logger.L.Warnw("load trolley: no loading table available, skip place",
				"line_id", lineID, "edge", edgeCode, "pattern", pattern)
		}
	}

	// 同一车上每个落筒的侧别：第 1 个落筒为 A，第 2 个为 B
	sideOf := func(i int) (geometry.SpindleSide, bool) {
		switch i {
		case 0:
			return geometry.SpindleA, true
		case 1:
			return geometry.SpindleB, true
		default:
			return 0, false
		}
	}

	var trolley *model.Trolley
	err := s.db.Transaction(func(tx *gorm.DB) error {
		existing, err := findTrolleyForLoad(tx, number, rfid)
		if err != nil {
			return err
		}
		now := time.Now()

		// 只把真正有"在卷绕机上待装"丝饼的落筒记到车上。
		// 页面可能把最近若干条落纱整批提交，已装过车的落筒再记一次会让
		// 应载数与车号归属都对不上；没有可装锭的落筒直接忽略。
		loaded := make([]int64, 0, len(doffingIDs))
		for _, id := range doffingIDs {
			var n int64
			if err := tx.Model(&model.Bobbin{}).
				Where("doffing_id = ? AND current_position = ?", id, "winder").
				Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				loaded = append(loaded, id)
			}
		}
		if len(loaded) == 0 {
			// 车已在册时视为重复点击（无新事实）；车不存在则不能凭空建一辆空车。
			if existing != nil {
				trolley = existing
				return nil
			}
			return ErrTrolleyNoBobbins
		}
		loadedJSON, err := json.Marshal(loaded)
		if err != nil {
			return err
		}

		if existing == nil {
			trolley = &model.Trolley{
				Number:      number,
				RFID:        rfid,
				LotID:       &lotID,
				DoffingIDs:  string(loadedJSON),
				LoadingTime: now,
				LineID:      &lineID,
				Status:      "loaded",
				CreatedAt:   now,
			}
			if err := tx.Create(trolley).Error; err != nil {
				return err
			}
		} else {
			// 并入同一辆车：落筒取并集、刷新装载时间。车的 lot/line 跟随
			// 最新一趟；丝饼自身仍带 lot，追溯不依赖这个汇总列。
			merged, err := mergeDoffingIDs(existing.DoffingIDs, loaded)
			if err != nil {
				return err
			}
			mergedJSON, err := json.Marshal(merged)
			if err != nil {
				return err
			}
			updates := map[string]any{
				"number":       number,
				"lot_id":       lotID,
				"line_id":      lineID,
				"doffing_ids":  string(mergedJSON),
				"loading_time": now,
				"status":       "loaded",
			}
			// 空串表示本次没扫到卡：保留车上已绑定的卡，不因一次无卡装载解绑。
			if rfid != "" {
				updates["rf_id"] = rfid
			}
			if err := tx.Model(&model.Trolley{}).Where("id = ?", existing.ID).
				Updates(updates).Error; err != nil {
				return err
			}
			existing.Number = number
			existing.LotID = &lotID
			existing.LineID = &lineID
			existing.DoffingIDs = string(mergedJSON)
			existing.LoadingTime = now
			existing.Status = "loaded"
			trolley = existing
		}

		for i, doffID := range doffingIDs {
			side, ok := sideOf(i)

			var bobbins []model.Bobbin
			if err := tx.Where("doffing_id = ? AND current_position = ?", doffID, "winder").
				Find(&bobbins).Error; err != nil {
				return err
			}

			for _, b := range bobbins {
				detail := map[string]any{"trolley_id": trolley.ID}

				if seq != nil && ok {
					place, err := seq.Place(pattern, b.PlaceInWinder, side)
					if err != nil {
						logger.L.Warnw("load trolley: place lookup failed",
							"edge", edgeCode, "pattern", pattern, "doffing", doffID,
							"place_in_winder", b.PlaceInWinder, "side", string(side), "error", err)
					} else {
						detail["place"] = place
					}
				}

				raw, _ := json.Marshal(detail)
				if err := tx.Model(&model.Bobbin{}).Where("id = ?", b.ID).Updates(map[string]any{
					"current_position": "trolley",
					"position_detail":  string(raw),
					"updated_at":       time.Now(),
				}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})

	return trolley, err
}

// findTrolleyForLoad 定位本次装车要并入的车。
//
// RFID 是车的物理身份，优先按它匹配；车号是人工抄写/键入的，可能笔误。
// 两者命中不同行、或同一车号已绑定了别的卡，都属于身份冲突，交现场核对——
// 擅自改写归属会让两辆车的装卸事实长期混在一起且无从发现。
func findTrolleyForLoad(tx *gorm.DB, number int, rfid string) (*model.Trolley, error) {
	var byNumber model.Trolley
	err := tx.Where("number = ?", number).Order("id DESC").First(&byNumber).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	numberFound := err == nil

	// 列名是 rf_id：GORM 把字段 RFID 转成 rf_id，写成 rfid 会让 SQL 报错
	// （SQLite 忽略、PostgreSQL 中止事务），判重随之失效。
	if rfid != "" {
		var byRFID model.Trolley
		err := tx.Where("rf_id = ?", rfid).Order("id DESC").First(&byRFID).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if err == nil {
			if byRFID.Number != number {
				return nil, ErrTrolleyIdentityConflict
			}
			return &byRFID, nil
		}
		if numberFound && byNumber.RFID != "" {
			return nil, ErrTrolleyIdentityConflict
		}
	}
	if numberFound {
		return &byNumber, nil
	}
	return nil, nil
}

// mergeDoffingIDs 把新落筒并入存量列表，保持首次出现顺序并去重。
//
// doffing_ids 是我们自己写的 JSON 列；解析失败说明数据被外部改坏，
// 直接报错回滚，绝不能静默丢弃已有落筒——那会让历史装载凭空消失。
func mergeDoffingIDs(existingJSON string, incoming []int64) ([]int64, error) {
	var merged []int64
	if existingJSON != "" {
		if err := json.Unmarshal([]byte(existingJSON), &merged); err != nil {
			return nil, fmt.Errorf("trolleys.doffing_ids 内容损坏: %w", err)
		}
	}
	seen := make(map[int64]struct{}, len(merged)+len(incoming))
	out := make([]int64, 0, len(merged)+len(incoming))
	out = append(out, merged...)
	for _, id := range merged {
		seen[id] = struct{}{}
	}
	for _, id := range incoming {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// loadingPattern 从线路主数据里取装载模式（旧库 spinning_sides.loading_side）。
//
// 存在 production_lines.config 里，例如 {"loading_pattern":"fdy"}。
// 取不到时返回空串，调用方因此不做位置计算——不猜模式。
func (s *ProductionService) loadingPattern(lineID int64) string {
	var line model.ProductionLine
	if err := s.db.First(&line, lineID).Error; err != nil || len(line.Config) == 0 {
		return ""
	}
	var cfg struct {
		LoadingPattern string `json:"loading_pattern"`
	}
	if err := json.Unmarshal(line.Config, &cfg); err != nil {
		return ""
	}
	return cfg.LoadingPattern
}

// --- Winder Status ---

type WinderStatus struct {
	Code             string     `json:"code"`
	Name             string     `json:"name"`
	Status           string     `json:"status"`
	ActiveLotID      *int64     `json:"active_lot_id,omitempty"`
	ActiveLotCode    string     `json:"active_lot_code,omitempty"`
	ActiveLotSpec    string     `json:"active_lot_spec,omitempty"`
	TodayDoffCount   int        `json:"today_doff_count"`
	TodayBobbinCount int        `json:"today_bobbin_count"`
	LastDoffingTime  *time.Time `json:"last_doffing_time,omitempty"`
}

func (s *ProductionService) WinderStatusByLine(lineCode string) ([]WinderStatus, error) {
	var equipment []model.Equipment
	if err := s.db.Where("type = ? AND line_code = ?", "winder", lineCode).
		Order("code").Find(&equipment).Error; err != nil {
		return nil, err
	}
	if len(equipment) == 0 {
		return []WinderStatus{}, nil
	}

	codes := make([]string, len(equipment))
	for i, e := range equipment {
		codes[i] = e.Code
	}

	type todayStat struct {
		WinderName  string
		DoffCount   int
		BobbinCount int
	}
	var stats []todayStat
	today := time.Now().Format("2006-01-02")
	s.db.Model(&model.Doffing{}).
		Select("winder_name, COUNT(*) as doff_count, COALESCE(SUM(bobbin_count),0) as bobbin_count").
		Where("winder_name IN ? AND DATE(created_at) = ?", codes, today).
		Group("winder_name").Find(&stats)
	statsMap := map[string]todayStat{}
	for _, st := range stats {
		statsMap[st.WinderName] = st
	}

	type lastDoff struct {
		WinderName string
		CreatedAt  time.Time
		LotID      int64
	}
	var lastDoffs []lastDoff
	s.db.Raw(`SELECT DISTINCT ON (winder_name) winder_name, created_at, lot_id
		FROM doffings WHERE winder_name IN (?)
		ORDER BY winder_name, created_at DESC`, codes).Scan(&lastDoffs)
	lastMap := map[string]lastDoff{}
	for _, ld := range lastDoffs {
		lastMap[ld.WinderName] = ld
	}

	lotIDs := map[int64]bool{}
	for _, ld := range lastDoffs {
		lotIDs[ld.LotID] = true
	}
	lotMap := map[int64]model.Lot{}
	if len(lotIDs) > 0 {
		ids := make([]int64, 0, len(lotIDs))
		for id := range lotIDs {
			ids = append(ids, id)
		}
		var lots []model.Lot
		s.db.Where("id IN ?", ids).Find(&lots)
		for _, l := range lots {
			lotMap[l.ID] = l
		}
	}

	results := make([]WinderStatus, len(equipment))
	for i, e := range equipment {
		ws := WinderStatus{Code: e.Code, Name: e.Name, Status: e.Status}
		if st, ok := statsMap[e.Code]; ok {
			ws.TodayDoffCount = st.DoffCount
			ws.TodayBobbinCount = st.BobbinCount
		}
		if ld, ok := lastMap[e.Code]; ok {
			ws.LastDoffingTime = &ld.CreatedAt
			ws.ActiveLotID = &ld.LotID
			if lot, ok2 := lotMap[ld.LotID]; ok2 {
				ws.ActiveLotCode = lot.Code
				ws.ActiveLotSpec = lot.Specification
			}
		}
		results[i] = ws
	}
	return results, nil
}

func (s *ProductionService) RecentDoffingsByWinder(winderName string, limit int) ([]model.Doffing, error) {
	var doffings []model.Doffing
	err := s.db.Where("winder_name = ?", winderName).
		Order("created_at DESC").Limit(limit).Find(&doffings).Error
	return doffings, err
}
