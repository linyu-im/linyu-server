package service

import (
	"testing"

	"github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"gorm.io/gorm"
)

func friendDB(t *testing.T) (*gorm.DB, *deliveryProbe) {
	t.Helper()
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.User{}, &model.Contacts{}, &model.Apply{}))
	requireDelivery(t, d.Create(&[]model.User{{ID: "a", Account: "alice"}, {ID: "b", Account: "bob"}}).Error)
	bus := &deliveryProbe{notified: make(chan struct{}, 1)}
	eventbus.GlobalBus = bus
	return d, bus
}

func TestFriendRequestRetryAndInvalidRecipients(t *testing.T) {
	d, bus := friendDB(t)
	send := func(id string) error {
		return ApplyService.ApplyAddFriend("a", &param.ApplyAddFriendParam{PeerId: id, ApplySource: "search"})
	}
	for _, id := range []string{"a", "missing"} {
		if send(id) == nil {
			t.Errorf("accepted invalid recipient %s", id)
		}
	}
	const total = 8
	errs := make(chan error, total)
	for range total {
		go func() { errs <- send("b") }()
	}
	for range total {
		requireDelivery(t, <-errs)
	}
	var requests []model.Apply
	requireDelivery(t, d.Find(&requests).Error)
	if len(requests) != 1 || len(bus.sent) != 1 {
		t.Fatalf("requests=%d events=%d", len(requests), len(bus.sent))
	}
	if err := ApplyService.ApplyAgreeFriend("a", &param.ApplyAgreeFriendParam{ApplyId: requests[0].ID}); err == nil {
		t.Fatal("sender approved own request")
	}
	requireDelivery(t, ApplyService.ApplyCancel("a", &param.ApplyCancelParam{ApplyId: requests[0].ID}))
	requireDelivery(t, send("b"))
}

func TestFriendDecisionClosesOldCopiesAndRollsBackOnFailure(t *testing.T) {
	d, bus := friendDB(t)
	seed := func(id, from, to string) {
		requireDelivery(t, d.Create(&model.Apply{ID: id, UserID: from, PeerID: to, Type: constant.ApplyType.Friend, Status: constant.ApplyStatus.Wait}).Error)
	}
	seed("10", "a", "b")
	seed("11", "a", "b")
	seed("12", "b", "a")
	decide := func(user, id string) error {
		return ApplyService.ApplyAgreeFriend(user, &param.ApplyAgreeFriendParam{ApplyId: id})
	}
	requireDelivery(t, d.Exec("CREATE TRIGGER no_pair BEFORE INSERT ON t_contacts WHEN NEW.user_id='a' BEGIN SELECT RAISE(ABORT,'test'); END").Error)
	if decide("b", "10") == nil {
		t.Fatal("incomplete relationship committed")
	}
	var waiting int64
	requireDelivery(t, d.Model(&model.Apply{}).Where("status=?", constant.ApplyStatus.Wait).Count(&waiting).Error)
	if waiting != 3 || len(bus.sent) != 0 || dao.ContactsDao.IsFriend(d, "b", "a") {
		t.Fatal("failed approval leaked state")
	}
	requireDelivery(t, d.Exec("DROP TRIGGER no_pair").Error)
	requireDelivery(t, decide("b", "10"))
	if !dao.ContactsDao.IsFriendBothAnd(d, "a", "b") {
		t.Fatal("missing reciprocal relationship")
	}
	seed("13", "b", "a")
	requireDelivery(t, ContactsService.ContactsFriendDelete("a", &param.ContactsFriendDeleteParam{UserId: "b"}))
	if decide("b", "11") == nil || decide("a", "12") == nil || decide("a", "13") == nil {
		t.Fatal("old request restored a removed friend")
	}
	if dao.ContactsDao.IsFriend(d, "a", "b") || !dao.ContactsDao.IsFriend(d, "b", "a") {
		t.Fatal("unexpected relationship after removal")
	}
}

func TestFriendDeleteCannotDropGroupContact(t *testing.T) {
	d, _ := friendDB(t)
	requireDelivery(t, d.Create(&model.Contacts{ID: "9", UserID: "a", PeerId: "g", PeerType: constant.ContactsPeerType.Group}).Error)
	if ContactsService.ContactsFriendDelete("a", &param.ContactsFriendDeleteParam{UserId: "g"}) == nil || !dao.ContactsDao.IsGroupContact(d, "a", "g") {
		t.Fatal("friend action modified group contact")
	}
}

func TestFriendDeleteOnlyRemovesUntypedLegacyContactWhenIDsOverlap(t *testing.T) {
	d, _ := friendDB(t)
	requireDelivery(t, d.Create(&model.Contacts{ID: "7", UserID: "a", PeerId: "b"}).Error)
	requireDelivery(t, d.Create(&model.Contacts{ID: "8", UserID: "a", PeerId: "b", PeerType: constant.ContactsPeerType.Group}).Error)
	requireDelivery(t, d.Create(&model.Chat{ID: "9", UserID: "a", PeerID: "b", SessionID: "group_b", SceneType: constant.SceneType.Group}).Error)
	requireDelivery(t, ContactsService.ContactsFriendDelete("a", &param.ContactsFriendDeleteParam{UserId: "b"}))
	var chats []model.Chat
	requireDelivery(t, d.Unscoped().Where("user_id = ? AND peer_id = ?", "a", "b").Find(&chats).Error)
	if len(chats) != 1 || chats[0].SceneType != constant.SceneType.Group {
		t.Fatal("friend deletion must only remove the private chat")
	}
	if dao.ContactsDao.IsFriend(d, "a", "b") || !dao.ContactsDao.IsGroupContact(d, "a", "b") {
		t.Fatal("friend deletion did not isolate the legacy contact from the group")
	}
}

func TestGroupLeaveKeepsSameIDPrivateChat(t *testing.T) {
	d, _ := friendDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Group{}, &model.GroupMember{}, &model.Notice{}))
	requireDelivery(t, d.Create(&model.Group{ID: "b", OwnerUserID: "x", CreatorUserID: "x", MemberNum: 2}).Error)
	requireDelivery(t, d.Create(&model.GroupMember{ID: "7", GroupID: "b", UserID: "a", MemberRole: constant.MemberRole.Member}).Error)
	requireDelivery(t, d.Create(&model.Contacts{ID: "8", UserID: "a", PeerId: "b", PeerType: constant.ContactsPeerType.Friend}).Error)
	requireDelivery(t, d.Create(&model.Contacts{ID: "9", UserID: "a", PeerId: "b", PeerType: constant.ContactsPeerType.Group}).Error)
	requireDelivery(t, d.Create(&model.Chat{ID: "10", UserID: "a", PeerID: "b", SessionID: "group_b", SceneType: constant.SceneType.Group}).Error)
	requireDelivery(t, GroupService.LeaveGroup("a", &param.GroupLeaveParam{GroupId: "b"}))
	var chats []model.Chat
	requireDelivery(t, d.Unscoped().Where("user_id = ? AND peer_id = ?", "a", "b").Find(&chats).Error)
	if len(chats) != 1 || chats[0].SceneType != constant.SceneType.User || !dao.ContactsDao.IsFriend(d, "a", "b") || dao.ContactsDao.IsGroupContact(d, "a", "b") {
		t.Fatal("leaving the group must keep the private chat and friend")
	}
}
