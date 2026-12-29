package dao

import (
	"errors"

	driveModel "github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var SpaceDao = newSpaceDao()

func newSpaceDao() *spaceDao {
	return &spaceDao{}
}

type spaceDao struct{}

func (d *spaceDao) GetByTypeAndTargetID(db *gorm.DB, spaceType string, targetId string) *driveModel.Space {
	result := &driveModel.Space{}
	if err := db.Where("space_type = ? AND target_id = ?", spaceType, targetId).First(result).Error; err != nil {
		return nil
	}
	return result
}

func (d *spaceDao) GetById(db *gorm.DB, id string) *driveModel.Space {
	result := &driveModel.Space{}
	if err := db.First(result, "id = ?", id).Error; err != nil {
		return nil
	}
	return result
}

func (d *spaceDao) Create(db *gorm.DB, space *driveModel.Space) error {
	return db.Create(space).Error
}

// LockSpace 在同一事务中串行化同一空间的目录、回收站和容量变更。
func (d *spaceDao) LockSpace(tx *gorm.DB, id string) error {
	return tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id").First(&driveModel.Space{}, "id = ?", id).Error
}

func (d *spaceDao) IncUsedBytesById(db *gorm.DB, id string, size int64, fileCount int64) error {
	if size < 0 || fileCount < 0 {
		return errors.New("param.error")
	}
	// 预检之后其他请求仍可能完成上传，最终扣减必须在同一条 SQL 中校验。
	result := db.Model(&driveModel.Space{}).
		Where("id = ? AND (quota_bytes = 0 OR used_bytes <= quota_bytes - ?)", id, size).
		Updates(map[string]interface{}{
			"used_bytes": gorm.Expr("used_bytes + ?", size),
			"file_count": gorm.Expr("file_count + ?", fileCount),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return errors.New("cloud-drive.space.quota-exceeded")
	}
	return nil
}

func (d *spaceDao) DecUsedBytesById(db *gorm.DB, id string, size int64, fileCount int64) error {
	return db.Model(&driveModel.Space{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"used_bytes": gorm.Expr("CASE WHEN used_bytes >= ? THEN used_bytes - ? ELSE 0 END", size, size),
			"file_count": gorm.Expr("CASE WHEN file_count >= ? THEN file_count - ? ELSE 0 END", fileCount, fileCount),
		}).Error
}
