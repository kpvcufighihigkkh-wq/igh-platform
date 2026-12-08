package model

import "time"

type Grade struct {
	ID        int64  `gorm:"primaryKey" json:"id"`
	Category  string `gorm:"size:16;uniqueIndex:idx_grade_cat_code" json:"category"`
	Code      string `gorm:"size:8;uniqueIndex:idx_grade_cat_code" json:"code"`
	Name      string `gorm:"size:32" json:"name"`
	SortOrder int    `json:"sort_order"`
}

type Defect struct {
	ID        int64     `gorm:"primaryKey" json:"id"`
	Code      string    `gorm:"size:32;uniqueIndex" json:"code"`
	Name      string    `gorm:"size:64" json:"name"`
	Category  string    `gorm:"size:32" json:"category,omitempty"`
	AutoGrade string    `gorm:"size:8" json:"auto_grade,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type WeighingRule struct {
	ID            int64     `gorm:"primaryKey" json:"id"`
	LotID         *int64    `gorm:"index" json:"lot_id,omitempty"`
	Specification string    `gorm:"size:64" json:"specification,omitempty"`
	MinWeight     float64   `gorm:"type:decimal(10,3)" json:"min_weight"`
	MaxWeight     float64   `gorm:"type:decimal(10,3)" json:"max_weight"`
	GradeCode     string    `gorm:"size:8" json:"grade_code"`
	CreatedAt     time.Time `json:"created_at"`
}

// DyeTest 是一条染判（染色判定）记录。
//
// 染判是批次级抽检：从批次抽若干丝锭送检，结果出来后回写整批等级。
// 记录本身保留判定依据（抽检锭、缺陷、判级人），便于事后追溯为什么降等；
// 降等结果写入 Bobbin.DyeGrade，与分拣/称重/外检等级一起取最差作为最终等级。
type DyeTest struct {
	ID         int64     `gorm:"primaryKey" json:"id"`
	LotID      int64     `gorm:"index" json:"lot_id"`
	LotCode    string    `gorm:"size:64;index" json:"lot_code"`
	SampleCode string    `gorm:"size:96" json:"sample_code,omitempty"` // 抽检丝锭编码
	GradeCode  string    `gorm:"size:8" json:"grade_code"`             // 判定等级（必须在等级表中）
	DefectCode string    `gorm:"size:32" json:"defect_code,omitempty"`
	Operator   string    `gorm:"size:64" json:"operator,omitempty"`
	TestedAt   time.Time `json:"tested_at"`
	Remark     string    `gorm:"size:255" json:"remark,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}
