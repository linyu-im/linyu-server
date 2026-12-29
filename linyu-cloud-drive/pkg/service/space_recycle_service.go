package service

import (
	"errors"
	"slices"
	"strings"

	driveDao "github.com/linyu-im/linyu-server/linyu-cloud-drive/internal/dao"
	driveModel "github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"gorm.io/gorm"
)

var SpaceRecycleService = newSpaceRecycleService()

func newSpaceRecycleService() *spaceRecycleService {
	return &spaceRecycleService{}
}

type spaceRecycleService struct{}

func (s *spaceRecycleService) ListUserRecycle(userId string) ([]*driveModel.SpaceRecycle, error) {
	space, err := SpaceService.GetOrCreateUserSpace(userId)
	if err != nil {
		return nil, err
	}
	return driveDao.SpaceRecycleDao.ListByUserIdAndSpaceId(db.RDB, userId, space.ID)
}

func (s *spaceRecycleService) RestoreUserRecycle(userId string, spaceRecycleIds []string) error {
	space, err := SpaceService.GetOrCreateUserSpace(userId)
	if err != nil {
		return err
	}
	return db.RDB.Transaction(func(tx *gorm.DB) error {
		if err := driveDao.SpaceDao.LockSpace(tx, space.ID); err != nil {
			return err
		}
		recycles, err := driveDao.SpaceRecycleDao.ListByIdsAndUserIdAndSpaceId(tx, spaceRecycleIds, userId, space.ID)
		if err != nil {
			return err
		}
		if len(recycles) == 0 {
			return errors.New("param.error")
		}
		ids, files, err := recycleFiles(tx, space.ID, recycles)
		if err != nil {
			return err
		}
		if len(files) != len(recycles) {
			return errors.New("param.error")
		}

		// 先恢复上层目录，再处理本次同时选中的独立子项。
		slices.SortFunc(files, func(a, b *driveModel.SpaceFile) int { return a.Level - b.Level })
		var totalSize, fileCount int64
		for _, file := range files {
			size, count, err := restoreTree(tx, file)
			if err != nil {
				return err
			}
			totalSize += size
			fileCount += count
		}
		if err := driveDao.SpaceRecycleDao.UnscopedDeleteByIds(tx, ids); err != nil {
			return err
		}
		if fileCount == 0 {
			return nil
		}
		return driveDao.SpaceDao.IncUsedBytesById(tx, space.ID, totalSize, fileCount)
	})
}

// recycleFiles 批量读取对应文件。旧数据中可能存在文件已清除但回收条目仍在的情况。
// 还原必须匹配全部文件，永久删除则允许顺带清理这些失效条目。
func recycleFiles(tx *gorm.DB, spaceID string, recycles []*driveModel.SpaceRecycle) ([]string, []*driveModel.SpaceFile, error) {
	ids := make([]string, len(recycles))
	fileIDs := make([]string, len(recycles))
	for i, recycle := range recycles {
		ids[i] = recycle.ID
		fileIDs[i] = recycle.SpaceFileID
	}
	files, err := driveDao.SpaceFileDao.ListByIdsUnscoped(tx, fileIDs)
	if err != nil {
		return nil, nil, err
	}
	for _, file := range files {
		if file.SpaceID != spaceID || !file.DeletedAt.Valid {
			return nil, nil, errors.New("param.error")
		}
	}
	return ids, files, nil
}

func restoreTree(tx *gorm.DB, file *driveModel.SpaceFile) (int64, int64, error) {
	// 如果上级目录仍在回收站，单独恢复的文件应放到根目录，避免随原父目录被清除。
	if file.ParentID != "root" && file.ParentID != "" {
		parents, err := driveDao.SpaceFileDao.ListByIds(tx, []string{file.ParentID})
		if err != nil {
			return 0, 0, err
		}
		parentID, newPath, level := "root", "/"+file.ID, 1
		if len(parents) == 1 && parents[0].SpaceID == file.SpaceID && parents[0].IsDir {
			// 兼容老版本只隐藏最上层目录的情况，父目录本身可能仍有已删除的祖先。
			parent := parents[0]
			pathIDs := strings.Split(strings.Trim(parent.Path, "/"), "/")
			var visible int64
			if err := tx.Model(&driveModel.SpaceFile{}).Where("space_id = ? AND id IN ? AND is_dir = ?", file.SpaceID, pathIDs, true).
				Count(&visible).Error; err != nil {
				return 0, 0, err
			}
			if visible == int64(len(pathIDs)) {
				parentID, newPath, level = file.ParentID, parent.Path+"/"+file.ID, parent.Level+1
			}
		}
		if newPath != file.Path || level != file.Level {
			if err := driveDao.SpaceFileDao.UpdateMove(tx.Unscoped(), file.ID, parentID, newPath, level); err != nil {
				return 0, 0, err
			}
			if file.IsDir {
				if err := driveDao.SpaceFileDao.UpdateDescendantsPathAndLevel(tx.Unscoped(), file.SpaceID, file.Path, newPath, level-file.Level); err != nil {
					return 0, 0, err
				}
			}
			file.Path = newPath
		}
	}

	ids := []string{file.ID}
	var size, count int64
	if file.IsDir {
		children, err := driveDao.SpaceFileDao.ListRestorableDescendants(tx, file)
		if err != nil {
			return 0, 0, err
		}
		for _, child := range children {
			ids = append(ids, child.ID)
			if !child.IsDir {
				size += child.FileSize
				count++
			}
		}
	} else {
		size, count = file.FileSize, 1
	}
	for batch := range slices.Chunk(ids, 500) {
		if err := driveDao.SpaceFileDao.ClearDeletedAtByIds(tx, batch); err != nil {
			return 0, 0, err
		}
	}
	return size, count, nil
}

func (s *spaceRecycleService) PermanentlyDeleteUserRecycle(userId string, spaceRecycleIds []string) error {
	space, err := SpaceService.GetOrCreateUserSpace(userId)
	if err != nil {
		return err
	}
	return db.RDB.Transaction(func(tx *gorm.DB) error {
		if err := driveDao.SpaceDao.LockSpace(tx, space.ID); err != nil {
			return err
		}
		recycles, err := driveDao.SpaceRecycleDao.ListByIdsAndUserIdAndSpaceIdIgnoreExpire(tx, spaceRecycleIds, userId, space.ID)
		if err != nil {
			return err
		}
		if len(recycles) == 0 {
			return errors.New("param.error")
		}
		ids, files, err := recycleFiles(tx, space.ID, recycles)
		if err != nil {
			return err
		}
		if err := driveDao.SpaceRecycleDao.UnscopedDeleteByIds(tx, ids); err != nil {
			return err
		}
		var fileIDs []string
		for _, file := range filterTopLevelSpaceFiles(files) {
			targets := []*driveModel.SpaceFile{file}
			if file.IsDir {
				targets, err = driveDao.SpaceFileDao.ListSelfAndDescendantsUnscoped(tx, space.ID, file.ID, file.Path)
				if err != nil {
					return err
				}
			}
			for _, target := range targets {
				fileIDs = append(fileIDs, target.ID)
				if !target.IsDir && target.PhysicalID != "" {
					if err := driveDao.PhysicalFileDao.FileRefDecById(tx, target.PhysicalID); err != nil {
						return err
					}
				}
			}
		}
		for batch := range slices.Chunk(fileIDs, 500) {
			if err := driveDao.SpaceRecycleDao.DeleteByFileIds(tx, space.ID, batch); err != nil {
				return err
			}
			if err := driveDao.SpaceFileDao.UnscopedDeleteByIds(tx, batch); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *spaceRecycleService) ClearUserRecycle(userId string) error {
	space, err := SpaceService.GetOrCreateUserSpace(userId)
	if err != nil {
		return err
	}
	ids, err := driveDao.SpaceRecycleDao.ListIdsByUserIdAndSpaceId(db.RDB, userId, space.ID)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	return s.PermanentlyDeleteUserRecycle(userId, ids)
}
