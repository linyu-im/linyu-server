package service

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/model"
	"gorm.io/gorm"
)

func TestDriveFirstOpenConcurrentRequests(t *testing.T) {
	d := setupDrive(t, 0)
	mustDrive(t, d.AutoMigrate(&model.SpaceMember{}))
	const requests = 3 // 空间信息、全部文件、目录树
	var misses, creates atomic.Int32
	release := make(chan struct{})
	mustDrive(t, d.Callback().Query().After("gorm:query").Register("test:simultaneous_misses", func(tx *gorm.DB) {
		if tx.Statement.Table != "t_space" || !errors.Is(tx.Error, gorm.ErrRecordNotFound) {
			return
		}
		if misses.Add(1) == requests {
			close(release)
		}
		select {
		case <-release:
		case <-time.After(3 * time.Second):
			t.Error("initial requests did not arrive together")
		}
	}))
	mustDrive(t, d.Callback().Create().Before("gorm:create").Register("test:count_space_inserts", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_space" {
			creates.Add(1)
		}
	}))
	results := make(chan *model.Space, requests)
	for range requests {
		go func() {
			space, err := SpaceService.GetOrCreateUserSpace("new")
			if err != nil {
				t.Error(err)
			}
			results <- space
		}()
	}
	var first *model.Space
	for range requests {
		s := <-results
		if s == nil || s.ID == "" || s.OwnerID != "new" {
			t.Error("no user space")
			continue
		}
		if first == nil {
			first = s
		} else if first == s || first.ID != s.ID {
			t.Error("expected independent snapshots of the same space")
		}
	}
	var members int64
	mustDrive(t, d.Model(&model.SpaceMember{}).Where("user_id = ?", "new").Count(&members).Error)
	if creates.Load() != 1 || members != 1 {
		t.Errorf("space insert attempts=%d, member rows=%d", creates.Load(), members)
	}
}

func TestDriveFirstOpenRetriesAfterOwnerWriteFailure(t *testing.T) {
	d := setupDrive(t, 0)
	mustDrive(t, d.AutoMigrate(&model.SpaceMember{}))
	mustDrive(t, d.Exec("CREATE TRIGGER fail_owner BEFORE INSERT ON t_space_member BEGIN SELECT RAISE(ABORT, 'test'); END").Error)
	if _, err := SpaceService.GetOrCreateUserSpace("new"); err == nil {
		t.Fatal("owner write failure not reported")
	}
	var count int64
	mustDrive(t, d.Model(&model.Space{}).Where("target_id = ?", "new").Count(&count).Error)
	if count != 0 {
		t.Fatal("space committed without owner")
	}
	mustDrive(t, d.Exec("DROP TRIGGER fail_owner").Error)
	space, err := SpaceService.GetOrCreateUserSpace("new")
	mustDrive(t, err)
	mustDrive(t, d.Model(&model.SpaceMember{}).Where("space_id = ? AND user_id = ?", space.ID, "new").Count(&count).Error)
	if count != 1 {
		t.Fatal("retry failed to restore membership")
	}
}
