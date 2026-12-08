package winding

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/edge/printer"
	"github.com/igh-platform/igh-platform/internal/shared/config"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
)

type handler struct {
	db     *gorm.DB
	edgeID string
	// prt 与 cfg 用于装车后打印丝车标签；二者任一为空时跳过打印
	prt *printer.Client
	cfg *config.EdgeConfig
}

func (h *handler) listLots(c *gin.Context) {
	status := c.DefaultQuery("status", "active")
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}

	var total int64
	q := h.db.Model(&model.Lot{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Count(&total)

	var lots []model.Lot
	q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&lots)

	c.JSON(http.StatusOK, types.Response{
		Code: 0,
		Data: gin.H{"total": total, "items": lots},
	})
}

func (h *handler) getLot(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var lot model.Lot
	if err := h.db.Preload("Weights").Preload("GradeRanges").First(&lot, id).Error; err != nil {
		c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "lot not found"})
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: lot})
}

func (h *handler) listDoffings(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}

	var total int64
	q := h.db.Model(&model.Doffing{})
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}
	if lineID := c.Query("line_id"); lineID != "" {
		q = q.Where("line_id = ?", lineID)
	}
	q.Count(&total)

	var doffings []model.Doffing
	q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&doffings)

	c.JSON(http.StatusOK, types.Response{
		Code: 0,
		Data: gin.H{"total": total, "items": doffings},
	})
}

type createDoffingReq struct {
	LineID      int64  `json:"line_id" binding:"required"`
	WinderName  string `json:"winder_name" binding:"required"`
	DoffNo      int    `json:"doff_no" binding:"required"`
	LotID       int64  `json:"lot_id" binding:"required"`
	ShiftID     *int64 `json:"shift_id"`
	BobbinCount int    `json:"bobbin_count" binding:"required,min=1"`
}

func (h *handler) createDoffing(c *gin.Context) {
	var req createDoffingReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}

	now := time.Now()
	err := h.db.Transaction(func(tx *gorm.DB) error {
		doffing := model.Doffing{
			LineID:      req.LineID,
			WinderName:  req.WinderName,
			DoffNo:      req.DoffNo,
			LotID:       req.LotID,
			ShiftID:     req.ShiftID,
			EndTime:     &now,
			BobbinCount: req.BobbinCount,
			CreatedAt:   now,
		}
		if err := tx.Create(&doffing).Error; err != nil {
			return err
		}

		bobbins := make([]model.Bobbin, req.BobbinCount)
		for i := range bobbins {
			bobbins[i] = model.Bobbin{
				DoffingID:       doffing.ID,
				PlaceInWinder:   i + 1,
				LotID:           req.LotID,
				Status:          "in_process",
				CurrentPosition: "winder",
				CreatedAt:       now,
				UpdatedAt:       now,
			}
		}
		return tx.Create(&bobbins).Error
	})

	if err != nil {
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Message: "doffing created"})
}

func (h *handler) listBobbins(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 50
	}

	var total int64
	q := h.db.Model(&model.Bobbin{})
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}
	if status := c.Query("status"); status != "" {
		q = q.Where("status = ?", status)
	}
	if doffingID := c.Query("doffing_id"); doffingID != "" {
		q = q.Where("doffing_id = ?", doffingID)
	}
	q.Count(&total)

	var bobbins []model.Bobbin
	q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&bobbins)

	c.JSON(http.StatusOK, types.Response{
		Code: 0,
		Data: gin.H{"total": total, "items": bobbins},
	})
}

func (h *handler) getBobbin(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var bobbin model.Bobbin
	if err := h.db.First(&bobbin, id).Error; err != nil {
		c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "bobbin not found"})
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: bobbin})
}

func (h *handler) listTrolleys(c *gin.Context) {
	status := c.Query("status")
	var trolleys []model.Trolley
	q := h.db.Model(&model.Trolley{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Order("id DESC").Limit(100).Find(&trolleys)

	// 统一成 {total, items}：工位页面都按 data.items 取值。
	// 返回裸数组会让列表静默为空，且不报错。
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"total": len(trolleys), "items": trolleys,
	}})
}

type loadTrolleyReq struct {
	Number     int    `json:"number" binding:"required"`
	RFID       string `json:"rfid"`
	LotID      int64  `json:"lot_id" binding:"required"`
	DoffingIDs string `json:"doffing_ids" binding:"required"`
	LineID     *int64 `json:"line_id"`
}

func (h *handler) loadTrolley(c *gin.Context) {
	var req loadTrolleyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}

	now := time.Now()
	var trolley model.Trolley
	// 本地建车 + outbox 入队同一事务：现场看到的"已装车"必须和中心
	// 收到的装车事实一致，不能一半成一半不成。
	err := h.db.Transaction(func(tx *gorm.DB) error {
		ids, err := parseDoffingIDs(req.DoffingIDs)
		if err != nil {
			return err
		}

		// 同车号二次装车并入已有车：与中心 LoadTrolley 同一套口径，
		// 列表里不会出现两行同一辆车，现场看到的"当前装载"才是完整的。
		existing, err := findLocalTrolley(tx, req.Number, req.RFID)
		if err != nil {
			return err
		}
		if existing == nil {
			trolley = model.Trolley{
				Number:      req.Number,
				RFID:        req.RFID,
				LotID:       &req.LotID,
				DoffingIDs:  req.DoffingIDs,
				LoadingTime: now,
				LineID:      req.LineID,
				Status:      "loaded",
				CreatedAt:   now,
			}
			if err := tx.Create(&trolley).Error; err != nil {
				return err
			}
		} else {
			merged, err := mergeLocalDoffingIDs(existing.DoffingIDs, ids)
			if err != nil {
				return err
			}
			updates := map[string]any{
				"number":       req.Number,
				"lot_id":       req.LotID,
				"line_id":      req.LineID,
				"doffing_ids":  merged,
				"loading_time": now,
				"status":       "loaded",
			}
			// 本次没扫到卡时保留原绑定，不因一次无卡装载解绑。
			if req.RFID != "" {
				updates["rf_id"] = req.RFID
			}
			if err := tx.Model(&model.Trolley{}).Where("id = ?", existing.ID).
				Updates(updates).Error; err != nil {
				return err
			}
			existing.Number = req.Number
			existing.LotID = &req.LotID
			existing.LineID = req.LineID
			existing.DoffingIDs = merged
			existing.LoadingTime = now
			existing.Status = "loaded"
			trolley = *existing
		}

		opDoffings := make([]map[string]any, 0, len(ids))
		var lineID, lotID int64
		for _, id := range ids {
			var d model.Doffing
			if err := tx.First(&d, id).Error; err != nil {
				return err
			}
			// 跨域不能用本地自增 id：中心按 (line, winder, doff_no, end_time)
			// 自然键解析。缺 end_time 就无法唯一定位，宁可报错不猜。
			if d.EndTime == nil {
				return fmt.Errorf("落筒 %d 缺少完成时间，无法上行", d.ID)
			}
			opDoffings = append(opDoffings, map[string]any{
				"winder_name": d.WinderName,
				"doff_no":     d.DoffNo,
				"end_time":    d.EndTime.Format(time.RFC3339),
			})
			if lineID == 0 {
				lineID = d.LineID
			}
			if lotID == 0 {
				lotID = d.LotID
			}
		}

		lineCode, err := localLineCode(tx, req.LineID, lineID)
		if err != nil {
			return err
		}
		lotCode, err := localLotCode(tx, req.LotID, lotID)
		if err != nil {
			return err
		}

		return outbox.Enqueue(tx, h.edgeID, outbox.EventTrolleyLoad,
			fmt.Sprintf("trolley:%d", req.Number), now.UnixNano(), map[string]any{
				"number":      req.Number,
				"rfid":        req.RFID,
				"lot_code":    lotCode,
				"line_code":   lineCode,
				"doffings":    opDoffings,
				"occurred_at": now.Format(time.RFC3339),
			})
	})
	if err != nil {
		// 车号与 RFID 指向不同车是现场可核对的输入冲突，
		// 与订单一端状态冲突同口径返回 409，而不是让现场以为服务坏了。
		if errors.Is(err, errTrolleyIdentityConflict) {
			c.JSON(http.StatusConflict, types.Response{Code: 409, Message: err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		return
	}
	// 装车已成功落库并入队，标签打印失败不影响这次装车事实。
	h.printTrolleyLabel(trolley)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: trolley})
}

// printTrolleyLabel 打印丝车标签。
//
// 触发点固定在"装车成功"：车上的落筒集合在这一次确定，之后再打就可能是
// 二次装车后的另一份内容，现场容易贴错。未配置打印机时静默跳过——
// 有些工位人工贴标，不该因此让装车接口报错。
func (h *handler) printTrolleyLabel(t model.Trolley) {
	if h.prt == nil || h.cfg == nil || h.cfg.Edge.TrolleyLabelPrinter == "" {
		return
	}

	ids, err := parseDoffingIDs(t.DoffingIDs)
	if err != nil {
		logger.L.Warnw("trolley label skipped: bad doffing ids",
			"trolley", t.Number, "error", err)
		return
	}

	var lineCode, lotCode string
	if t.LineID != nil {
		h.db.Model(&model.ProductionLine{}).Where("id = ?", *t.LineID).Pluck("code", &lineCode)
	}
	if t.LotID != nil {
		h.db.Model(&model.Lot{}).Where("id = ?", *t.LotID).Pluck("code", &lotCode)
	}
	var bobbinCount int64
	if len(ids) > 0 {
		h.db.Model(&model.Bobbin{}).Where("doffing_id IN ?", ids).Count(&bobbinCount)
	}

	data := struct {
		TrolleyNumber int
		LotCode       string
		LineCode      string
		DoffCount     int
		BobbinCount   int64
		RFID          string
		LoadingTime   string
		Timestamp     string
		BarCode       string
	}{
		TrolleyNumber: t.Number,
		LotCode:       lotCode,
		LineCode:      lineCode,
		DoffCount:     len(ids),
		BobbinCount:   bobbinCount,
		RFID:          t.RFID,
		LoadingTime:   t.LoadingTime.Format("2006/01/02 15:04"),
		Timestamp:     time.Now().Format("2006/01/02 15:04"),
		// 条码用车号的十进制字符串：现场扫码枪读的是车号
		BarCode: strconv.Itoa(t.Number),
	}
	if err := h.prt.PrintTemplate(h.cfg.Edge.TrolleyLabelPrinter, "trolley", data); err != nil {
		logger.L.Warnw("trolley label print failed",
			"trolley", t.Number, "printer", h.cfg.Edge.TrolleyLabelPrinter, "error", err)
	}
}

// parseDoffingIDs 解析前端传来的逗号分隔落筒 id。
func parseDoffingIDs(raw string) ([]int64, error) {
	parts := strings.Split(raw, ",")
	ids := make([]int64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		id, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("非法落筒 id: %s", p)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("doffing_ids 为空")
	}
	return ids, nil
}

// errTrolleyIdentityConflict 表示车号与 RFID 指向了不同的车。
//
// 同车号二次装车允许并入（见 loadTrolley），但两个身份字段互相矛盾时
// 无法判断以谁为准，只能交现场核对——擅自合并会把两辆车的事混到一起。
var errTrolleyIdentityConflict = errors.New("车号与 RFID 指向不同的料车")

// findLocalTrolley 定位本地要并入的车，规则与中心 LoadTrolley 一致：
// RFID 优先，车号兜底；两者矛盾即冲突。
func findLocalTrolley(tx *gorm.DB, number int, rfid string) (*model.Trolley, error) {
	var byNumber model.Trolley
	err := tx.Where("number = ?", number).Order("id DESC").First(&byNumber).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	numberFound := err == nil

	// 列名是 rf_id（GORM 把字段 RFID 转成 rf_id），写成 rfid 会静默查空。
	if rfid != "" {
		var byRFID model.Trolley
		err := tx.Where("rf_id = ?", rfid).Order("id DESC").First(&byRFID).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if err == nil {
			if byRFID.Number != number {
				return nil, errTrolleyIdentityConflict
			}
			return &byRFID, nil
		}
		if numberFound && byNumber.RFID != "" {
			return nil, errTrolleyIdentityConflict
		}
	}
	if numberFound {
		return &byNumber, nil
	}
	return nil, nil
}

// mergeLocalDoffingIDs 把新落筒并入存量列表，去重且保持顺序。
//
// 本地 doffing_ids 历史上有两种写法：逗号串与 JSON 数组，都要认。
// 解析失败直接报错回滚，绝不静默丢弃已有落筒。
func mergeLocalDoffingIDs(existing string, incoming []int64) (string, error) {
	old, err := parseLocalDoffingIDs(existing)
	if err != nil {
		return "", fmt.Errorf("本地 doffing_ids 内容损坏: %w", err)
	}
	seen := make(map[int64]struct{}, len(old)+len(incoming))
	out := make([]int64, 0, len(old)+len(incoming))
	out = append(out, old...)
	for _, id := range old {
		seen[id] = struct{}{}
	}
	for _, id := range incoming {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	parts := make([]string, len(out))
	for i, id := range out {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ","), nil
}

// parseLocalDoffingIDs 兼容逗号串与 JSON 数组两种存量写法。
func parseLocalDoffingIDs(raw string) ([]int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.HasPrefix(raw, "[") {
		var ids []int64
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			return nil, err
		}
		return ids, nil
	}
	return parseDoffingIDs(raw)
}

// localLineCode 解析产线编码：优先请求里的 line_id，回退到落筒所属产线。
func localLineCode(tx *gorm.DB, reqLineID *int64, doffingLineID int64) (string, error) {
	id := doffingLineID
	if reqLineID != nil && *reqLineID > 0 {
		id = *reqLineID
	}
	if id <= 0 {
		return "", fmt.Errorf("无法确定产线，装车结果不上行")
	}
	var line model.ProductionLine
	if err := tx.Select("code").First(&line, id).Error; err != nil {
		return "", fmt.Errorf("查询产线编码失败（line_id=%d）: %w", id, err)
	}
	return line.Code, nil
}

// localLotCode 解析批号：优先请求里的 lot_id，回退到落筒所属批次。
func localLotCode(tx *gorm.DB, reqLotID, doffingLotID int64) (string, error) {
	id := doffingLotID
	if reqLotID > 0 {
		id = reqLotID
	}
	if id <= 0 {
		return "", fmt.Errorf("无法确定批次，装车结果不上行")
	}
	var lot model.Lot
	if err := tx.Select("code").First(&lot, id).Error; err != nil {
		return "", fmt.Errorf("查询批号失败（lot_id=%d）: %w", id, err)
	}
	return lot.Code, nil
}

func (h *handler) dailyOutput(c *gin.Context) {
	days, _ := strconv.Atoi(c.DefaultQuery("days", "7"))
	since := time.Now().AddDate(0, 0, -days)

	type row struct {
		Date        string `json:"date"`
		DoffCount   int    `json:"doff_count"`
		BobbinCount int    `json:"bobbin_count"`
	}
	var results []row
	h.db.Model(&model.Doffing{}).
		Select("DATE(created_at) as date, COUNT(*) as doff_count, SUM(bobbin_count) as bobbin_count").
		Where("created_at >= ?", since).
		Group("DATE(created_at)").Order("date").
		Find(&results)

	c.JSON(http.StatusOK, types.Response{Code: 0, Data: results})
}

func (h *handler) winderStats(c *gin.Context) {
	type stat struct {
		TotalDoffings int `json:"total_doffings"`
		TotalBobbins  int `json:"total_bobbins"`
		TodayDoffs    int `json:"today_doffs"`
		TodayBobbins  int `json:"today_bobbins"`
	}
	var s stat

	var totalDoffings, totalBobbins int64
	h.db.Model(&model.Doffing{}).Count(&totalDoffings)
	h.db.Model(&model.Bobbin{}).Count(&totalBobbins)

	today := time.Now().Format("2006-01-02")
	var todayDoffs, todayBobbins int64
	h.db.Model(&model.Doffing{}).Where("date(created_at) = ?", today).Count(&todayDoffs)
	h.db.Model(&model.Bobbin{}).Where("date(created_at) = ?", today).Count(&todayBobbins)

	s.TotalDoffings = int(totalDoffings)
	s.TotalBobbins = int(totalBobbins)
	s.TodayDoffs = int(todayDoffs)
	s.TodayBobbins = int(todayBobbins)

	c.JSON(http.StatusOK, types.Response{Code: 0, Data: s})
}
