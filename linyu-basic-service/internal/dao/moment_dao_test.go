package dao

import (
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/localtime"
	"gorm.io/gorm"
)

func TestMomentWindowUsesStoredTimeZone(t *testing.T) {
	d, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(err)
	pool, err := d.DB()
	must(err)
	defer pool.Close()
	must(d.AutoMigrate(&model.Moment{}, &model.MomentSetting{}, &model.MomentVisible{}))
	must(d.Exec("CREATE TABLE t_user(id TEXT, username TEXT, user_level INTEGER, deleted_at TEXT)").Error)
	must(d.Exec("CREATE TABLE t_contacts(user_id TEXT, peer_id TEXT, deleted_at TEXT)").Error)
	must(d.Exec("INSERT INTO t_contacts(user_id, peer_id) VALUES ('a', 'b')").Error)
	now := time.Now().In(localtime.Location)
	for _, days := range []int64{3, 30, 180} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			if err := d.Save(&model.MomentSetting{UserID: "b", ExpireDays: days}).Error; err != nil {
				t.Fatal(err)
			}
			cutoff := now.AddDate(0, 0, -int(days))
			for _, hours := range []int{-1, 1} {
				m := &model.Moment{ID: fmt.Sprint(hours), UserID: "b", VisibleType: "all", CreatedAt: localtime.LocalTime(cutoff.Add(time.Duration(hours) * time.Hour))}
				if err := d.Create(m).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, view := range []string{"b", ""} {
				var rows []model.Moment
				if err := MomentDao.BuildMomentQuery(d, "a", view).Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].ID != "1" {
					t.Errorf("view %q should only include the newer post, got %d posts", view, len(rows))
				}
			}
			if err := d.Exec("DELETE FROM t_moment").Error; err != nil {
				t.Fatal(err)
			}
		})
	}
}
