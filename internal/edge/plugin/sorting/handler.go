package sorting

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/igh-platform/igh-platform/internal/edge/outbox"
	"github.com/igh-platform/igh-platform/internal/shared/logger"
	"github.com/igh-platform/igh-platform/internal/shared/model"
	"github.com/igh-platform/igh-platform/internal/shared/types"
	"gorm.io/gorm"
)

var gradeRank = map[string]int{
	"AAA": 1, "AA": 2, "AA1": 3, "AA2": 4, "A1": 5, "A": 6,
}

type handler struct {
	db     *gorm.DB
	edgeID string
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

	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{"total": total, "items": bobbins}})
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

// getBobbinByCode 按丝锭编码查询。
//
// 这是外检扫码的入口：扫码枪读出的是标签上的编码
// （如 250416A-L01-W3L-250416093015-012-03），不是自增 id。
// 之前只有按 id 的查询，等于扫码在数据层根本走不通。
//
// 已实测：gin 1.9.1 允许 /bobbins/by-code/:code 与 /bobbins/:id 共存，
// 且请求按静态段优先正确分发，不会把 "by-code" 当成 id。
func (h *handler) getBobbinByCode(c *gin.Context) {
	code := c.Param("code")
	var bobbin model.Bobbin
	if err := h.db.Where("code = ?", code).First(&bobbin).Error; err != nil {
		// 扫到库里没有的码是常态（扫错、贴错、别的产线的锭）。
		// 用 404 让现场能区分"查无此锭"和系统故障，而不是笼统报错。
		c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "bobbin not found"})
		return
	}
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: bobbin})
}

func (h *handler) listGrades(c *gin.Context) {
	q := h.db.Model(&model.Grade{})
	if cat := c.Query("category"); cat != "" {
		q = q.Where("category = ?", cat)
	}
	var grades []model.Grade
	q.Order("sort_order ASC").Find(&grades)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: grades})
}

func (h *handler) listDefects(c *gin.Context) {
	var defects []model.Defect
	h.db.Find(&defects)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: defects})
}

func (h *handler) listWeighingRules(c *gin.Context) {
	q := h.db.Model(&model.WeighingRule{})
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}
	var rules []model.WeighingRule
	q.Find(&rules)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: rules})
}

type sortingReq struct {
	// BobbinID 与 BobbinCode 二选一：扫码枪给的是编码，页面不再让人手打 id。
	BobbinID   int64  `json:"bobbin_id"`
	BobbinCode string `json:"bobbin_code"`
	Grade      string `json:"grade" binding:"required"`
	// DefectCode 可能是单个代码，也可能是多个以逗号分隔（现场允许多选）。
	// 保持字符串类型而不是改成数组：bobbins.defect_code 是 varchar(32)，
	// 既有数据和 ERP 侧都按字符串处理，改类型会波及整条链。
	DefectCode string `json:"defect_code"`
}

func (h *handler) setSorting(c *gin.Context) {
	var req sortingReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}
	if req.BobbinID <= 0 && req.BobbinCode == "" {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "缺少 bobbin_id 或 bobbin_code"})
		return
	}

	occurred := time.Now()
	var bobbinID, newRev int64
	var finalGrade, code string

	// 本地写入与 outbox 入队同一事务：要么都成，要么都不成。
	// 否则会出现"本地判级了、中心永远不知道"的静默不一致。
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var b model.Bobbin
		var err error
		if req.BobbinCode != "" {
			err = tx.Where("code = ?", req.BobbinCode).First(&b).Error
		} else {
			err = tx.First(&b, req.BobbinID).Error
		}
		if err != nil {
			return err
		}

		updates := map[string]any{
			"sorting_grade":    req.Grade,
			"current_position": "sorting",
			"rev":              b.Rev + 1,
		}
		if req.DefectCode != "" {
			updates["defect_code"] = req.DefectCode
		}
		if err := tx.Model(&model.Bobbin{}).Where("id = ?", b.ID).Updates(updates).Error; err != nil {
			return err
		}
		if err := h.computeFinalGradeTx(tx, b.ID); err != nil {
			return err
		}

		bobbinID, newRev = b.ID, b.Rev+1
		var after model.Bobbin
		tx.Select("final_grade").First(&after, b.ID)
		finalGrade = after.FinalGrade

		code = req.BobbinCode
		if code == "" {
			code = b.Code
		}
		if code == "" {
			// 历史数据没有编码：跨域无法解析，宁可不入队也不发一条中心必然
			// 拒绝的记录（20 次后转 dead 只会制造噪音）。
			logger.L.Warnw("sorting: 丝锭缺少编码，判级结果不上行", "bobbin_id", b.ID)
			return nil
		}
		return outbox.Enqueue(tx, h.edgeID, outbox.EventSortingSet, code, b.Rev, map[string]any{
			"bobbin_code": code,
			"grade":       req.Grade,
			"defect_code": req.DefectCode,
			"occurred_at": occurred.Format(time.RFC3339),
		})
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "bobbin not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		return
	}

	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"bobbin_id":   bobbinID,
		"rev":         newRev,
		"final_grade": finalGrade,
	}})
}

type weighingReq struct {
	// BobbinID 与 BobbinCode 二选一，与判级一致：扫码枪只给编码。
	BobbinID   int64   `json:"bobbin_id"`
	BobbinCode string  `json:"bobbin_code"`
	Weight     float64 `json:"weight" binding:"required"`
}

func (h *handler) setWeighing(c *gin.Context) {
	var req weighingReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: err.Error()})
		return
	}
	if req.BobbinID <= 0 && req.BobbinCode == "" {
		c.JSON(http.StatusBadRequest, types.Response{Code: 400, Message: "缺少 bobbin_id 或 bobbin_code"})
		return
	}

	occurred := time.Now()
	var newRev int64
	var finalGrade, weightGrade, code string

	// 称重结果写失败必须报错：返回 200 会让现场以为这一锭已经记了重量，
	// 实际没有，最终等级会按空重量算出来。outbox 同样与写入同事务。
	err := h.db.Transaction(func(tx *gorm.DB) error {
		var b model.Bobbin
		var err error
		if req.BobbinCode != "" {
			err = tx.Where("code = ?", req.BobbinCode).First(&b).Error
		} else {
			err = tx.First(&b, req.BobbinID).Error
		}
		if err != nil {
			return err
		}

		weightGrade = h.evaluateWeightGradeTx(tx, b.LotID, req.Weight)
		newRev = b.Rev + 1
		if err := tx.Model(&model.Bobbin{}).Where("id = ?", b.ID).Updates(map[string]any{
			"weight":       req.Weight,
			"weight_grade": weightGrade,
			"rev":          newRev,
		}).Error; err != nil {
			return err
		}
		if err := h.computeFinalGradeTx(tx, b.ID); err != nil {
			return err
		}
		var after model.Bobbin
		tx.Select("final_grade").First(&after, b.ID)
		finalGrade = after.FinalGrade

		code = req.BobbinCode
		if code == "" {
			code = b.Code
		}
		if code == "" {
			logger.L.Warnw("sorting: 丝锭缺少编码，称重结果不上行", "bobbin_id", b.ID)
			return nil
		}
		return outbox.Enqueue(tx, h.edgeID, outbox.EventWeighingSet, code, b.Rev, map[string]any{
			"bobbin_code": code,
			"weight":      req.Weight,
			"occurred_at": occurred.Format(time.RFC3339),
		})
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, types.Response{Code: 404, Message: "bobbin not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, types.Response{Code: 500, Message: err.Error()})
		return
	}

	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"rev":          newRev,
		"weight_grade": weightGrade,
		"final_grade":  finalGrade,
	}})
}

func (h *handler) gradeDistribution(c *gin.Context) {
	type dist struct {
		FinalGrade string `json:"final_grade"`
		Count      int    `json:"count"`
	}

	q := h.db.Model(&model.Bobbin{}).
		Select("final_grade, count(*) as count").
		Where("final_grade IS NOT NULL AND final_grade != ''").
		Group("final_grade")
	if lotID := c.Query("lot_id"); lotID != "" {
		q = q.Where("lot_id = ?", lotID)
	}

	var results []dist
	q.Find(&results)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: results})
}

func (h *handler) listLots(c *gin.Context) {
	status := c.DefaultQuery("status", "active")
	var lots []model.Lot
	q := h.db.Model(&model.Lot{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Order("id DESC").Limit(100).Find(&lots)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"total": len(lots), "items": lots,
	}})
}

func (h *handler) listTrolleys(c *gin.Context) {
	status := c.Query("status")
	var trolleys []model.Trolley
	q := h.db.Model(&model.Trolley{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	q.Order("id DESC").Limit(100).Find(&trolleys)
	c.JSON(http.StatusOK, types.Response{Code: 0, Data: gin.H{
		"total": len(trolleys), "items": trolleys,
	}})
}

// computeFinalGrade 按"最差等级"规则重算最终等级。
//
// 返回 error 而不是静默忽略：调用方要据此判断是否真的写入成功。
// 早期版本吞掉所有错误，写失败时接口仍返回 200，
// 现场看到"已保存"但等级根本没变。
//
// 两个"无需计算"的情况（丝饼不存在、尚未分拣）返回 nil：
// 那是业务上的空操作，不是失败。
func (h *handler) computeFinalGrade(bobbinID int64) error {
	return h.computeFinalGradeTx(h.db, bobbinID)
}

// computeFinalGradeTx 允许在业务事务内重算，保证等级与事实列同一事务可见。
func (h *handler) computeFinalGradeTx(tx *gorm.DB, bobbinID int64) error {
	var bobbin model.Bobbin
	if err := tx.First(&bobbin, bobbinID).Error; err != nil {
		return err
	}
	if bobbin.SortingGrade == "" {
		return nil
	}

	worst := bobbin.SortingGrade
	for _, g := range []string{bobbin.WeightGrade, bobbin.VisionGrade} {
		if g == "" || g == "pass" {
			continue
		}
		if gradeRank[g] > gradeRank[worst] {
			worst = g
		}
	}

	return tx.Model(&model.Bobbin{}).Where("id = ?", bobbinID).
		Update("final_grade", worst).Error
}

// evaluateWeightGrade 按称重规则给丝饼定等（与中心 SetWeighingResult 同一口径）。
//
// 规则语义是「区间对应等级」：重量落在哪条区间就取那条等级的等级；
// 同一批次常配嵌套窗口，必须由窄到宽匹配，否则宽窗口会架空窄窗口；
// 全部区间之外判最低等级 A，不能返回 pass——出规格的丝饼不能当良品。
// 批次规则优先，无批次规则时回退全局规则（lot_id IS NULL）。
// 旧实现方向相反：重量越出区间才取该规则等级，3.35kg 会被 AAA 规则误判。
func (h *handler) evaluateWeightGrade(lotID int64, weight float64) string {
	return h.evaluateWeightGradeTx(h.db, lotID, weight)
}

// evaluateWeightGradeTx 允许在业务事务内定等，避免读到事务外的旧规则。
func (h *handler) evaluateWeightGradeTx(tx *gorm.DB, lotID int64, weight float64) string {
	var rules []model.WeighingRule
	if err := tx.Where("lot_id = ?", lotID).Find(&rules).Error; err != nil || len(rules) == 0 {
		var global []model.WeighingRule
		if err := tx.Where("lot_id IS NULL").Find(&global).Error; err != nil {
			return "pass"
		}
		rules = global
	}
	return matchWeightGrade(rules, weight)
}

// matchWeightGrade 按区间宽度升序匹配，同宽时等级更好者优先，
// 保证结果不依赖数据库返回顺序；无规则时返回 pass。
func matchWeightGrade(rules []model.WeighingRule, weight float64) string {
	if len(rules) == 0 {
		return "pass"
	}
	sorted := make([]model.WeighingRule, len(rules))
	copy(sorted, rules)
	rankOf := func(code string) int {
		if r, ok := gradeRank[code]; ok {
			return r
		}
		return len(gradeRank) + 1
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		wi := sorted[i].MaxWeight - sorted[i].MinWeight
		wj := sorted[j].MaxWeight - sorted[j].MinWeight
		if wi != wj {
			return wi < wj
		}
		return rankOf(sorted[i].GradeCode) < rankOf(sorted[j].GradeCode)
	})
	for _, r := range sorted {
		if weight >= r.MinWeight && weight <= r.MaxWeight {
			return r.GradeCode
		}
	}
	return "A"
}
