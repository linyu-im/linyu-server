package service

import (
	"slices"
	"testing"

	"github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
)

func TestGroupJoinNotifiesOnlyNewContactsAfterCommit(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Group{}, &model.Contacts{}, &model.User{}, &model.Apply{}))
	for _, id := range []string{"b", "c", "d", "e"} {
		requireDelivery(t, d.Create(&[]model.Contacts{
			{ID: "a" + id, UserID: "a", PeerId: id, PeerType: constant.ContactsPeerType.Friend},
			{ID: id + "a", UserID: id, PeerId: "a", PeerType: constant.ContactsPeerType.Friend},
		}).Error)
	}
	bus := &deliveryProbe{notified: make(chan struct{}, 1)}
	eventbus.GlobalBus = bus
	group, err := GroupService.GroupCreate("a", &param.GroupCreateParam{GroupMemberList: []string{"b", "a", "c", "b", "outside"}})
	requireDelivery(t, err)
	if group.MemberNum != 3 {
		t.Fatalf("unexpected member count: %d", group.MemberNum)
	}
	invite := &param.GroupInviteMemberParam{GroupId: group.ID, GroupMemberList: []string{"b", "d", "d", "outside"}}
	requireDelivery(t, GroupService.InviteMember("a", invite))
	requireDelivery(t, GroupService.InviteMember("a", invite))
	// Fail the last transaction step. A rolled-back member must not see a ghost group.
	requireDelivery(t, d.Exec("CREATE TRIGGER fail_count BEFORE UPDATE ON t_group BEGIN SELECT RAISE(ABORT, 'rollback'); END").Error)
	invite.GroupMemberList = []string{"e"}
	if GroupService.InviteMember("a", invite) == nil || dao.ContactsDao.IsGroupContact(d, "e", group.ID) {
		t.Fatal("invitation should have been rolled back")
	}
	if len(bus.sent) != 4 {
		t.Fatalf("got %d events, want four", len(bus.sent))
	}
	ids := map[string]bool{}
	for i, want := range [][]string{{"b", "c"}, {"d"}} {
		e := bus.sent[2*i]
		refresh := bus.sent[2*i+1]
		slices.Sort(refresh.ToUserIds)
		if refresh.Data.Content.(map[string]string)["action"] != "group_members_changed" ||
			!slices.Equal(refresh.ToUserIds, [][]string{{"a"}, {"a", "b", "c"}}[i]) {
			t.Fatalf("unexpected membership refresh %+v", refresh)
		}
		if e.FromUserId != "a" || !slices.Equal(e.ToUserIds, want) || e.Data.Type != constant.WsDataType.Notify || e.Data.SeqId == "" || ids[e.Data.SeqId] {
			t.Fatalf("unexpected event: %+v", e)
		}
		ids[e.Data.SeqId] = true
		payload := e.Data.Content.(map[string]string)
		if payload["action"] != "group_joined" || payload["groupId"] != group.ID {
			t.Fatalf("unexpected payload: %+v", payload)
		}
		for _, id := range want {
			if !dao.ContactsDao.IsGroupContact(d, id, group.ID) {
				t.Fatalf("missing group contact for %s", id)
			}
		}
	}
}
