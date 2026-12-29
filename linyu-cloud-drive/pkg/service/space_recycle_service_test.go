package service

import (
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func mustDrive(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setupDrive(t *testing.T, quota int64) *gorm.DB {
	t.Helper()
	return setupDriveDB(t, quota, ":memory:")
}

func setupDriveDB(t *testing.T, quota int64, path string) *gorm.DB {
	t.Helper()
	utils.InitSnowflake()
	d, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	mustDrive(t, err)
	conn, err := d.DB()
	mustDrive(t, err)
	conn.SetMaxOpenConns(1)
	prev := db.RDB
	db.RDB = d
	t.Cleanup(func() {
		db.RDB = prev
		conn.Close()
	})
	mustDrive(t, d.AutoMigrate(&model.Space{}, &model.SpaceFile{}, &model.SpaceRecycle{}, &model.PhysicalFile{}))
	mustDrive(t, d.Create(&model.Space{ID: "s", SpaceType: "user", TargetID: "u", OwnerID: "u", QuotaBytes: quota}).Error)
	return d
}

func seedFolder(t *testing.T) *gorm.DB {
	t.Helper()
	d := setupDrive(t, 0)
	addFolder(t, d)
	return d
}

func addFolder(t *testing.T, d *gorm.DB) {
	t.Helper()
	mustDrive(t, d.Create(&model.PhysicalFile{ID: "p", FileHash: "hash", FileSize: 100, RefCount: 1}).Error)
	mustDrive(t, d.Create(&[]model.SpaceFile{
		{ID: "dir", SpaceID: "s", UserID: "u", FileName: "dir", ParentID: "root", Path: "/dir", Level: 1, IsDir: true},
		{ID: "f", SpaceID: "s", UserID: "u", FileName: "f", ParentID: "dir", Path: "/dir/f", Level: 2, FileSize: 100, PhysicalID: "p"},
	}).Error)
	mustDrive(t, d.Model(&model.Space{}).Where("id = ?", "s").Updates(map[string]any{"used_bytes": 100, "file_count": 1}).Error)
}

func trash(t *testing.T, id string) string {
	t.Helper()
	mustDrive(t, SpaceService.DeleteUserSpaceFiles("u", []string{id}))
	var entry model.SpaceRecycle
	mustDrive(t, db.RDB.First(&entry, "space_file_id = ?", id).Error)
	return entry.ID
}

func checkUsage(t *testing.T, size, count int64) {
	t.Helper()
	space, err := SpaceService.GetOrCreateUserSpace("u")
	mustDrive(t, err)
	if space.UsedBytes != size || space.FileCount != count {
		t.Errorf("space has %d bytes/%d files, want %d/%d", space.UsedBytes, space.FileCount, size, count)
	}
}

func TestRestoreParentExcludesPreviouslyDeletedFile(t *testing.T) {
	seedFolder(t)
	item, dir := trash(t, "f"), trash(t, "dir")
	mustDrive(t, SpaceRecycleService.RestoreUserRecycle("u", []string{dir}))
	checkUsage(t, 0, 0)
	mustDrive(t, SpaceRecycleService.RestoreUserRecycle("u", []string{item}))
	checkUsage(t, 100, 1)
}

func TestDeletingDirectoryHidesItsFilesUntilRestore(t *testing.T) {
	seedFolder(t)
	dir := trash(t, "dir")
	files, err := SpaceService.ListUserSpaceAllFiles("u", "root")
	mustDrive(t, err)
	if len(files) != 0 {
		t.Error("deleted directory's contents still visible in file search")
	}
	mustDrive(t, SpaceRecycleService.RestoreUserRecycle("u", []string{dir}))
	files, err = SpaceService.ListUserSpaceAllFiles("u", "root")
	mustDrive(t, err)
	if len(files) != 1 || files[0].ID != "f" {
		t.Fatal("restored folder missing file")
	}
	checkUsage(t, 100, 1)
}

func TestPurgeDirectoryRemovesDescendantRecycleEntries(t *testing.T) {
	d := seedFolder(t)
	trash(t, "f")
	dir := trash(t, "dir")
	mustDrive(t, SpaceRecycleService.PermanentlyDeleteUserRecycle("u", []string{dir}))
	var n int64
	mustDrive(t, d.Model(&model.SpaceRecycle{}).Count(&n).Error)
	if n != 0 {
		t.Errorf("orphaned recycle entries: %d", n)
	}
	var physical model.PhysicalFile
	mustDrive(t, d.First(&physical).Error)
	if physical.RefCount != 0 {
		t.Errorf("unexpected ref count %d", physical.RefCount)
	}
	mustDrive(t, SpaceRecycleService.ClearUserRecycle("u"))
}

func TestClearRecycleAlsoCleansMissingLegacyFile(t *testing.T) {
	d := setupDrive(t, 0)
	mustDrive(t, d.Create(&model.SpaceRecycle{ID: "old", SpaceID: "s", UserID: "u", SpaceFileID: "gone"}).Error)
	mustDrive(t, SpaceRecycleService.ClearUserRecycle("u"))
	var n int64
	mustDrive(t, d.Model(&model.SpaceRecycle{}).Count(&n).Error)
	if n != 0 {
		t.Fatal("clear did not remove orphan")
	}
}

func TestRestoredFileSurvivesPurgeOfDeletedParent(t *testing.T) {
	d := seedFolder(t)
	item, dir := trash(t, "f"), trash(t, "dir")
	mustDrive(t, SpaceRecycleService.RestoreUserRecycle("u", []string{item}))
	mustDrive(t, SpaceRecycleService.PermanentlyDeleteUserRecycle("u", []string{dir}))
	var f model.SpaceFile
	mustDrive(t, d.First(&f, "id = ?", "f").Error)
	if f.ParentID != "root" || f.Path != "/f" || f.Level != 1 {
		t.Errorf("restored file not accessible: %+v", f)
	}
	checkUsage(t, 100, 1)
}

func TestParallelUploadChecksCannotOverbookSpace(t *testing.T) {
	d := setupDrive(t, 100)
	physical := &model.PhysicalFile{ID: "p", FileHash: "hash", FileSize: 60}
	mustDrive(t, d.Create(physical).Error)
	// Both requests perform their preflight before either transaction commits.
	mustDrive(t, SpaceService.CheckUserSpaceQuota("u", 60))
	mustDrive(t, SpaceService.CheckUserSpaceQuota("u", 60))
	upload := func(name string) error {
		return SpaceFileService.CreateUserFileFromPhysicalFile("u", &param.UploadFileInfoParam{
			ParentID: "root", FileName: name, FileHash: "hash", FileSize: 60,
		}, physical)
	}
	mustDrive(t, upload("one"))
	if err := upload("two"); err == nil || err.Error() != "cloud-drive.space.quota-exceeded" {
		t.Errorf("second upload should exceed quota, got %v", err)
	}
	checkUsage(t, 60, 1)
	mustDrive(t, d.First(physical).Error)
	var n int64
	mustDrive(t, d.Model(&model.SpaceFile{}).Count(&n).Error)
	if physical.RefCount != 1 || n != 1 {
		t.Fatalf("failed upload changed refs or files: %d, %d", physical.RefCount, n)
	}
}

func TestInstantUploadRejectsMismatchedSize(t *testing.T) {
	d := setupDrive(t, 0)
	p := &model.PhysicalFile{ID: "p", FileHash: "hash", FileSize: 60}
	mustDrive(t, d.Create(p).Error)
	err := SpaceFileService.CreateUserFileFromPhysicalFile("u", &param.UploadFileInfoParam{
		ParentID: "root", FileName: "f", FileHash: "hash", FileSize: 55,
	}, p)
	if err == nil {
		t.Fatal("instant upload bound an outdated physical file")
	}
	checkUsage(t, 0, 0)
}

func TestRestoreRejectsOverQuotaAndRollsBackTree(t *testing.T) {
	d := seedFolder(t)
	dir := trash(t, "dir")
	mustDrive(t, d.Model(&model.Space{}).Where("id = ?", "s").Update("quota_bytes", 90).Error)
	if err := SpaceRecycleService.RestoreUserRecycle("u", []string{dir}); err == nil || err.Error() != "cloud-drive.space.quota-exceeded" {
		t.Fatalf("unexpected error: %v", err)
	}
	checkUsage(t, 0, 0)
	var n int64
	mustDrive(t, d.Model(&model.SpaceFile{}).Count(&n).Error)
	if n != 0 {
		t.Fatal("quota rejection exposed part of the directory")
	}
	mustDrive(t, d.Model(&model.Space{}).Where("id = ?", "s").Update("quota_bytes", 100).Error)
	mustDrive(t, SpaceRecycleService.RestoreUserRecycle("u", []string{dir}))
	checkUsage(t, 100, 1)
}

func TestLegacyParentOnlyDeletionDoesNotHideRestoredGrandchild(t *testing.T) {
	d := seedFolder(t)
	mustDrive(t, d.Create(&model.SpaceFile{ID: "sub", SpaceID: "s", UserID: "u", FileName: "sub", ParentID: "dir", Path: "/dir/sub", Level: 2, IsDir: true}).Error)
	mustDrive(t, d.Model(&model.SpaceFile{}).Where("id = ?", "f").Updates(map[string]any{"parent_id": "sub", "path": "/dir/sub/f", "level": 3}).Error)
	file := trash(t, "f")
	// Older releases hid only the parent and left the intermediate directory unmarked.
	mustDrive(t, d.Delete(&model.SpaceFile{}, "id = ?", "dir").Error)
	mustDrive(t, d.Create(&model.SpaceRecycle{ID: "old", SpaceID: "s", UserID: "u", SpaceFileID: "dir"}).Error)
	mustDrive(t, SpaceRecycleService.RestoreUserRecycle("u", []string{file}))
	mustDrive(t, SpaceRecycleService.ClearUserRecycle("u"))
	files, err := SpaceService.ListUserSpaceFiles("u", "root")
	mustDrive(t, err)
	if len(files) != 1 || files[0].ID != "f" {
		t.Fatal("restored file was lost with its hidden grandparent")
	}
	checkUsage(t, 100, 1)
}

func TestMovedDirectoryStillOwnsPreviouslyDeletedDescendants(t *testing.T) {
	d := seedFolder(t)
	trash(t, "f")
	mustDrive(t, d.Create(&model.SpaceFile{ID: "dest", SpaceID: "s", UserID: "u", FileName: "dest", ParentID: "root", Path: "/dest", Level: 1, IsDir: true}).Error)
	mustDrive(t, SpaceService.MoveUserSpaceFiles("u", []string{"dir"}, "dest"))
	dir := trash(t, "dir")
	mustDrive(t, SpaceRecycleService.PermanentlyDeleteUserRecycle("u", []string{dir}))
	var n int64
	mustDrive(t, d.Model(&model.SpaceRecycle{}).Count(&n).Error)
	if n != 0 {
		t.Fatal("moved directory failed to update recycled descendant paths")
	}
}

func TestMoveCannotDetachTreeWhenConcurrentDeleteCommits(t *testing.T) {
	for _, deletedID := range []string{"dir", "dest"} {
		t.Run(deletedID, func(t *testing.T) {
			d := setupDriveDB(t, 0, filepath.Join(t.TempDir(), "concurrent.db"))
			mustDrive(t, d.Exec("PRAGMA journal_mode=WAL").Error)
			conn, err := d.DB()
			mustDrive(t, err)
			conn.SetMaxOpenConns(2)
			addFolder(t, d)
			mustDrive(t, d.Create(&model.SpaceFile{ID: "dest", SpaceID: "s", UserID: "u", ParentID: "root", Path: "/dest", Level: 1, IsDir: true}).Error)

			// WAL permits a second connection to commit a deletion after the source
			// read. The move must not continue with that stale snapshot.
			fired := false
			var deleteErr error
			mustDrive(t, d.Callback().Query().After("gorm:query").Register("test:delete-after-read", func(q *gorm.DB) {
				rows, ok := q.Statement.Dest.(*[]*model.SpaceFile)
				if !fired && ok && len(*rows) == 1 && (*rows)[0].ID == "dir" {
					fired = true
					deleteErr = SpaceService.DeleteUserSpaceFiles("u", []string{deletedID})
				}
			}))
			err = SpaceService.MoveUserSpaceFiles("u", []string{"dir"}, "dest")
			if !fired {
				t.Fatal("concurrent delete was not exercised")
			}
			mustDrive(t, deleteErr)
			if err == nil {
				t.Error("move succeeded after concurrent delete")
			}
			var entry model.SpaceRecycle
			mustDrive(t, d.First(&entry, "space_file_id = ?", deletedID).Error)
			mustDrive(t, SpaceRecycleService.RestoreUserRecycle("u", []string{entry.ID}))
			files, err := SpaceService.ListUserSpaceFiles("u", "dir")
			mustDrive(t, err)
			if len(files) != 1 || files[0].Path != "/dir/f" {
				t.Fatal("directory and descendants no longer share the original path")
			}
			checkUsage(t, 100, 1)
		})
	}
}

func TestMoveStopsWhenDirectoryUpdateAffectsNoRows(t *testing.T) {
	d := seedFolder(t)
	mustDrive(t, d.Create(&model.SpaceFile{ID: "dest", SpaceID: "s", UserID: "u", ParentID: "root", Path: "/dest", Level: 1, IsDir: true}).Error)
	mustDrive(t, d.Exec("CREATE TRIGGER skip_move BEFORE UPDATE OF parent_id ON t_space_file WHEN OLD.id='dir' BEGIN SELECT RAISE(IGNORE); END").Error)
	if err := SpaceService.MoveUserSpaceFiles("u", []string{"dir"}, "dest"); err == nil {
		t.Error("move succeeded without changing the directory")
	}
	var f model.SpaceFile
	mustDrive(t, d.First(&f, "id = ?", "f").Error)
	if f.Path != "/dir/f" {
		t.Errorf("child moved alone: %s", f.Path)
	}
}
