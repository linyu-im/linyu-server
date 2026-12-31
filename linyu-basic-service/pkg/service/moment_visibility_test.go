package service

import (
	"testing"
	"time"

	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
)

func TestMomentInteractionMatchesAudience(t *testing.T) {
	d, _ := friendDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Moment{}, &model.MomentSetting{}, &model.MomentVisible{}, &model.MomentComment{}, &model.MomentLike{}))
	for _, pair := range [][2]string{{"a", "b"}, {"b", "a"}} {
		requireDelivery(t, createContactIfNotExist(d, pair[0], pair[1]))
	}
	for _, tc := range []struct {
		name, audience, viewer, listed string
		days                           int64
		allow                          bool
	}{
		{"public", "all", "b", "", 0, true},
		{"self", "private", "a", "", -1, true},
		{"private", "private", "b", "", 0, false},
		{"included", "include", "b", "b", 0, true},
		{"not included", "include", "b", "c", 0, false},
		{"excluded", "exclude", "b", "b", 0, false},
		{"other excluded", "exclude", "b", "c", 0, true},
		{"hidden", "all", "b", "", -1, false},
		{"expired", "all", "b", "", 1, false},
		{"still visible", "all", "b", "", 7, true},
		{"author past expiry", "private", "a", "", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			post := &model.Moment{ID: tc.name, UserID: "a", VisibleType: tc.audience}
			requireDelivery(t, d.Create(post).Error)
			requireDelivery(t, d.Model(post).UpdateColumn("created_at", time.Now().AddDate(0, 0, -3)).Error)
			if tc.listed != "" {
				requireDelivery(t, d.Create(&model.MomentVisible{ID: tc.name, UserID: tc.listed, MomentID: post.ID, VisibleType: tc.audience}).Error)
			}
			requireDelivery(t, MomentService.UpdateExpireDays("a", tc.days))
			_, likeErr := MomentService.MomentLikeAdd(tc.viewer, post.ID)
			_, commentErr := MomentService.MomentCommentAdd(tc.viewer, &param.MomentCommentAddParam{MomentId: post.ID, Content: "你好"})
			if (likeErr == nil) != tc.allow || (commentErr == nil) != tc.allow {
				t.Errorf("expected interaction=%v, like error=%v, comment error=%v", tc.allow, likeErr, commentErr)
			}
			for _, row := range []any{&model.MomentLike{}, &model.MomentComment{}} {
				var count int64
				requireDelivery(t, d.Model(row).Where("moment_id = ?", post.ID).Count(&count).Error)
				if (tc.allow && count != 1) || (!tc.allow && count != 0) {
					t.Errorf("unexpected %T count %d", row, count)
				}
			}
		})
	}
}
