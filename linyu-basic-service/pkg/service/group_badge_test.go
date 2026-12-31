package service

import (
	"testing"

	"github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"gorm.io/gorm"
)

func badgeDB(t *testing.T) *gorm.DB {
	t.Helper()
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Group{}, &model.User{}, &model.UserBadge{}, &model.Apply{}, &model.Notice{}))
	requireDelivery(t, d.Create(&model.Group{ID: "g", OwnerUserID: "a"}).Error)
	for _, user := range []string{"a", "b", "c"} {
		role := constant.MemberRole.Admin
		if user == "c" {
			role = constant.MemberRole.Member
		}
		requireDelivery(t, d.Create(&model.GroupMember{ID: user, GroupID: "g", UserID: user, MemberRole: role}).Error)
	}
	return d
}

func badgeRequest(id string) *model.Apply {
	return &model.Apply{ID: id, PeerID: "g", UserID: "applicant" + id, Type: constant.ApplyType.Group, Status: constant.ApplyStatus.Wait}
}

func assertGroupBadge(t *testing.T, user string, want int) {
	t.Helper()
	list, err := UserBadgeService.List(user)
	requireDelivery(t, err)
	if len(list) != 2 {
		t.Fatalf("internal cursors should not appear as extra badges: %d rows", len(list))
	}
	for _, item := range list {
		if item.BadgeCode == constant.BadgeCode.GroupNotion {
			if item.UnreadCount != want {
				t.Fatalf("user %s group badge=%d, want %d", user, item.UnreadCount, want)
			}
			return
		}
	}
	t.Fatal("missing group badge")
}

func TestGroupBadgeAudienceAndPendingState(t *testing.T) {
	d := badgeDB(t)
	requireDelivery(t, d.Create(badgeRequest("10")).Error)
	assertGroupBadge(t, "c", 0)
	assertGroupBadge(t, "applicant10", 0)
	assertGroupBadge(t, "a", 1)
	assertGroupBadge(t, "b", 1)
	requireDelivery(t, d.Model(&model.GroupMember{}).Where("id = ?", "b").Update("member_role", constant.MemberRole.Member).Error)
	assertGroupBadge(t, "b", 0)
	for i, status := range []string{constant.ApplyStatus.Reject, constant.ApplyStatus.Cancel, constant.ApplyStatus.Agree} {
		id := []string{"10", "11", "12"}[i]
		if i > 0 {
			requireDelivery(t, d.Create(badgeRequest(id)).Error)
		}
		assertGroupBadge(t, "a", 1)
		requireDelivery(t, d.Model(&model.Apply{}).Where("id = ?", id).Update("status", status).Error)
		assertGroupBadge(t, "a", 0)
	}
}

func TestGroupBadgeCursorsAdvanceIndependently(t *testing.T) {
	d := badgeDB(t)
	addNotice := func(id string) {
		requireDelivery(t, d.Create(&model.Notice{ID: id, UserID: "a", Type: constant.NoticeType.Group}).Error)
	}
	requireDelivery(t, d.Create(badgeRequest("99")).Error)
	addNotice("1000")
	assertGroupBadge(t, "a", 2)
	_, err := NoticeService.GroupNotices("a", false)
	requireDelivery(t, err)
	assertGroupBadge(t, "a", 2)
	_, err = NoticeService.GroupList("a")
	requireDelivery(t, err)
	assertGroupBadge(t, "a", 1)
	_, err = ApplyService.ApplyGroupList("a")
	requireDelivery(t, err)
	assertGroupBadge(t, "a", 0)
	assertGroupBadge(t, "b", 1)
	addNotice("1001")
	requireDelivery(t, d.Create(badgeRequest("100")).Error)
	assertGroupBadge(t, "a", 2)
	_, err = ApplyService.ApplyGroupList("a")
	requireDelivery(t, err)
	assertGroupBadge(t, "a", 1)
	_, err = NoticeService.GroupList("a")
	requireDelivery(t, err)
	assertGroupBadge(t, "a", 0)
}

func TestGroupBadgeNoticeReadCannotRewind(t *testing.T) {
	d := badgeDB(t)
	requireDelivery(t, d.Create(&model.Notice{ID: "100", UserID: "a", Type: constant.NoticeType.Group}).Error)
	_, err := NoticeService.GroupList("a")
	requireDelivery(t, err)
	requireDelivery(t, dao.UserBadgeDao.UpsertLastReadID(d, "a", constant.BadgeCode.GroupNotion, "98"))
	requireDelivery(t, dao.UserBadgeDao.UpsertLastReadID(d, "a", constant.BadgeCode.GroupNotion, "0"))
	assertGroupBadge(t, "a", 0)
}

type badgeEvents struct {
	eventbus.EventBus
	sent []event.WsDataEvent
}

func (b *badgeEvents) Publish(e event.Event) error {
	b.sent = append(b.sent, e.(event.WsDataEvent))
	return nil
}

func TestGroupBadgeOnlyNewlyReadIncomingRequestsNotifySelf(t *testing.T) {
	d := badgeDB(t)
	bus := &badgeEvents{EventBus: eventbus.GlobalBus}
	eventbus.GlobalBus = bus
	own := badgeRequest("9000")
	own.UserID, own.PeerID = "a", "other"
	requireDelivery(t, d.Create(own).Error)
	requireDelivery(t, d.Create(badgeRequest("99")).Error)
	_, err := ApplyService.GroupRequests("a", false)
	requireDelivery(t, err)
	assertGroupBadge(t, "a", 1)
	if len(bus.sent) != 0 {
		t.Fatal("prefetch emitted a read event")
	}
	for i := 0; i < 2; i++ {
		_, err = ApplyService.ApplyGroupList("a")
		requireDelivery(t, err)
		assertGroupBadge(t, "a", 0)
	}
	if len(bus.sent) != 1 {
		t.Fatalf("got %d read events, want 1", len(bus.sent))
	}
	requireDelivery(t, d.Create(badgeRequest("100")).Error)
	assertGroupBadge(t, "a", 1)
	_, err = ApplyService.ApplyGroupList("a")
	requireDelivery(t, err)
	requireDelivery(t, markGroupBadgeRead("a", groupApplyBadge, "99"))
	assertGroupBadge(t, "a", 0)
	requireDelivery(t, d.Create(&model.Notice{ID: "8", UserID: "a", Type: constant.NoticeType.Group}).Error)
	for i := 0; i < 2; i++ {
		_, err = NoticeService.GroupList("a")
		requireDelivery(t, err)
	}
	if len(bus.sent) != 3 {
		t.Fatalf("got %d read events, want 3", len(bus.sent))
	}
	for _, e := range bus.sent {
		if len(e.ToUserIds) != 1 || e.ToUserIds[0] != "a" || e.Data.Content.(map[string]string)["action"] != "group_requests_changed" {
			t.Fatalf("unexpected read event: %+v", e)
		}
	}
}

func TestGroupBadgeDeletedGroupAndRequestAreIgnored(t *testing.T) {
	d := badgeDB(t)
	requireDelivery(t, d.Create(badgeRequest("12")).Error)
	requireDelivery(t, d.Delete(badgeRequest("12")).Error)
	assertGroupBadge(t, "a", 0)
	requireDelivery(t, d.Create(badgeRequest("13")).Error)
	requireDelivery(t, d.Delete(&model.Group{ID: "g"}).Error)
	assertGroupBadge(t, "a", 0)
	list, err := ApplyService.ApplyGroupList("a")
	requireDelivery(t, err)
	if len(list) != 0 {
		t.Fatalf("deleted group still visible: %d requests", len(list))
	}
}
