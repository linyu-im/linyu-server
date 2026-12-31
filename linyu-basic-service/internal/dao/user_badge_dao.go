package dao

import (
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var UserBadgeDao = newUserBadgeDao()

func newUserBadgeDao() *userBadgeDao {
	return &userBadgeDao{}
}

type userBadgeDao struct{}

func (d *userBadgeDao) UpsertLastReadID(db *gorm.DB, userId string, badgeCode string, lastReadId string) error {
	_, err := d.AdvanceLastReadID(db, userId, badgeCode, lastReadId)
	return err
}

// 条件更新避免多端迟到的请求覆盖更新的已读位置，只有真正推进才通知其他设备。
func (d *userBadgeDao) AdvanceLastReadID(db *gorm.DB, userId, badgeCode, lastReadId string) (bool, error) {
	badge := &basicModel.UserBadge{
		UserID:     userId,
		BadgeCode:  badgeCode,
		LastReadID: "0",
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(badge).Error; err != nil {
		return false, err
	}
	tx := db.Model(&basicModel.UserBadge{}).Where("user_id = ? AND badge_code = ?", userId, badgeCode).
		Where("(LENGTH(last_read_id) < ? OR (LENGTH(last_read_id) = ? AND last_read_id < ?))", len(lastReadId), len(lastReadId), lastReadId).
		Update("last_read_id", lastReadId)
	return tx.RowsAffected > 0, tx.Error
}

func (d *userBadgeDao) ListByUserId(db *gorm.DB, userId string) ([]*basicModel.UserBadge, error) {
	var list []*basicModel.UserBadge
	if err := db.Where("user_id = ?", userId).Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (d *userBadgeDao) GetByUserIdAndCode(db *gorm.DB, userId string, badgeCode string) *basicModel.UserBadge {
	result := &basicModel.UserBadge{}
	if err := db.Where("user_id = ? AND badge_code = ?", userId, badgeCode).First(result).Error; err != nil {
		return nil
	}
	return result
}

func (d *userBadgeDao) Create(db *gorm.DB, badge *basicModel.UserBadge) error {
	return db.Create(badge).Error
}
