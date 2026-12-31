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

func TestChatListSkipsLegacyDepartedGroups(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Group{}, &model.Contacts{}, &model.User{}))
	for _, id := range []string{"joined", "left", "dissolved"} {
		if id != "dissolved" {
			requireDelivery(t, d.Create(&model.Group{ID: id, Name: "群聊" + id}).Error)
		}
		if id != "left" {
			requireDelivery(t, d.Create(&model.GroupMember{ID: id, UserID: "a", GroupID: id}).Error)
		}
		requireDelivery(t, d.Create(&model.Chat{ID: id, UserID: "a", PeerID: id, SceneType: "group", SessionID: "group_" + id}).Error)
		requireDelivery(t, createGroupContactIfNotExist(d, "a", id))
	}
	contacts, err := dao.ContactsDao.ContactsGroupList(d, "a")
	requireDelivery(t, err)
	found, err := dao.ContactsDao.ContactsGroupSearch(d, "a", "群聊")
	requireDelivery(t, err)
	for _, items := range [][]*model.Contacts{contacts, found} {
		if len(items) != 1 || items[0].PeerId != "joined" {
			t.Fatalf("unexpected groups: %+v", items)
		}
	}
	list, err := ChatService.ChatList("a")
	requireDelivery(t, err)
	var peers []string
	for _, chat := range list {
		peers = append(peers, chat.PeerID)
	}
	slices.Sort(peers)
	if !slices.Equal(peers, []string{"b", "joined"}) {
		t.Fatalf("unexpected chats: %v", peers)
	}
}

func TestStaleGroupApplicationCannotRestoreMembership(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Group{}, &model.Contacts{}, &model.Notice{}, &model.Apply{}))
	requireDelivery(t, d.Create(&model.Group{ID: "g", OwnerUserID: "a", CreatorUserID: "a", MemberNum: 1}).Error)
	requireDelivery(t, d.Create(&model.GroupMember{ID: "a", UserID: "a", GroupID: "g", MemberRole: constant.MemberRole.Admin}).Error)
	requireDelivery(t, d.Create(&model.Contacts{ID: "ac", UserID: "a", PeerId: "c", PeerType: constant.ContactsPeerType.Friend}).Error)
	req := &param.ApplyAddGroupParam{GroupId: "g", ApplySource: constant.ApplySource.Search}
	for _, viaInvite := range []bool{false, true} {
		for range 2 {
			requireDelivery(t, ApplyService.ApplyAddGroup("c", req))
		}
		var pending []model.Apply
		requireDelivery(t, pendingGroupRequests(d, "g").Find(&pending).Error)
		if len(pending) != 1 {
			t.Fatalf("got %d pending applications", len(pending))
		}
		old := pending[0]
		old.ID = "other-" + old.ID
		requireDelivery(t, d.Create(&old).Error)
		if viaInvite {
			requireDelivery(t, GroupService.InviteMember("a", &param.GroupInviteMemberParam{GroupId: "g", GroupMemberList: []string{"c"}}))
		} else {
			requireDelivery(t, ApplyService.DecideGroup("a", pending[0].ID, true))
		}
		var count int64
		requireDelivery(t, pendingGroupRequests(d, "g").Count(&count).Error)
		if count != 0 {
			t.Fatal("old application left pending")
		}
		requireDelivery(t, GroupService.LeaveGroup("c", &param.GroupLeaveParam{GroupId: "g"}))
		if ApplyService.DecideGroup("a", old.ID, true) == nil || GroupService.IsGroupMember("g", "c") {
			t.Fatal("stale request restored membership")
		}
	}
	requireDelivery(t, GroupService.GroupDissolve("a", &param.GroupDissolveParam{GroupId: "g"}))
	if ApplyService.ApplyAddGroup("c", req) == nil {
		t.Fatal("applied to a dissolved group")
	}
}

func TestGroupLifecycleKeepsDepartedChatsClosed(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Group{}, &model.Contacts{}, &model.Notice{}, &model.Apply{}))
	requireDelivery(t, d.Create(&model.Group{ID: "g", OwnerUserID: "a", CreatorUserID: "a", MemberNum: 3}).Error)
	for _, id := range []string{"a", "b", "c"} {
		role := constant.MemberRole.Admin
		if id == "c" {
			role = constant.MemberRole.Member
		}
		requireDelivery(t, d.Create(&model.GroupMember{ID: id, UserID: id, GroupID: "g", MemberRole: role}).Error)
		requireDelivery(t, createGroupContactIfNotExist(d, id, "g"))
	}
	requireDelivery(t, d.Create(&model.Contacts{ID: "ac", UserID: "a", PeerId: "c", PeerType: constant.ContactsPeerType.Friend}).Error)
	chat := &param.ChatCreateParam{PeerId: "g", SceneType: "group"}
	text := &param.SendMessageToUserParam{SessionId: "group_g", MsgType: "text", Content: deliveryMessage("").Content}
	_, err := ChatService.ChatCreate("c", chat)
	requireDelivery(t, err)
	probe := &deliveryProbe{}
	eventbus.GlobalBus = probe
	expectEvent := func(action string, targets ...string) {
		t.Helper()
		if len(probe.sent) == 0 {
			t.Fatalf("missing %s event", action)
		}
		e := probe.sent[0]
		probe.sent = probe.sent[1:]
		payload := e.Data.Content.(map[string]string)
		slices.Sort(e.ToUserIds)
		if e.Data.Type != "notify" || payload["action"] != action || payload["groupId"] != "g" || !slices.Equal(e.ToUserIds, targets) {
			t.Fatalf("invalid %s event: %+v %+v", action, e, payload)
		}
	}
	assertClosed := func(id string) {
		t.Helper()
		if _, err := ChatService.ChatCreate(id, chat); err == nil {
			t.Fatal("departed member reopened chat")
		}
		if _, err := MessageService.MessageList(id, &param.MessageListParam{SessionId: "group_g"}); err == nil {
			t.Fatal("departed member read history")
		}
		msg, err := MessageService.SendMessage(id, text)
		requireDelivery(t, err)
		if msg.Status != "failed" {
			t.Fatal("departed member sent message")
		}
		var count int64
		requireDelivery(t, d.Model(&model.Chat{}).Where("user_id=? AND peer_id=?", id, "g").Count(&count).Error)
		if count != 0 || dao.ContactsDao.IsGroupContact(d, id, "g") {
			t.Fatalf("ghost group for %s", id)
		}
	}
	if GroupService.LeaveGroup("a", &param.GroupLeaveParam{GroupId: "g"}) == nil {
		t.Fatal("owner cannot leave")
	}
	if GroupService.TransferOwner("a", &param.GroupTransferOwnerParam{GroupId: "g", NewOwnerId: "outside"}) == nil {
		t.Fatal("non-member became owner")
	}
	remove := &param.GroupRemoveMemberParam{GroupId: "g", GroupMemberList: []string{"a", "b", "c", "c", "outside"}}
	if GroupService.RemoveMember("c", remove) == nil {
		t.Fatal("ordinary member can remove others")
	}
	requireDelivery(t, GroupService.RemoveMember("b", remove))
	expectEvent("group_removed", "c")
	expectEvent("group_members_changed", "a", "b")
	assertClosed("c")
	eventbus.GlobalBus = eventbus.NewLocalEventBus()
	sent, err := MessageService.SendMessage("a", text)
	requireDelivery(t, err)
	if sent.Status == "failed" {
		t.Fatal("remaining group members cannot send")
	}
	assertClosed("c")
	eventbus.GlobalBus = probe
	invite := &param.GroupInviteMemberParam{GroupId: "g", GroupMemberList: []string{"c"}}
	requireDelivery(t, GroupService.InviteMember("a", invite))
	expectEvent("group_joined", "c")
	expectEvent("group_members_changed", "a", "b")
	_, err = ChatService.ChatCreate("c", chat)
	requireDelivery(t, err)
	requireDelivery(t, GroupService.LeaveGroup("c", &param.GroupLeaveParam{GroupId: "g"}))
	expectEvent("group_left", "c")
	expectEvent("group_members_changed", "a", "b")
	assertClosed("c")
	requireDelivery(t, d.Create(&model.Apply{ID: "join", Type: constant.ApplyType.Group, Status: constant.ApplyStatus.Wait, UserID: "c", PeerID: "g"}).Error)
	requireDelivery(t, ApplyService.DecideGroup("a", "join", true))
	expectEvent("group_joined", "c")
	expectEvent("group_members_changed", "a", "b")
	requireDelivery(t, GroupService.TransferOwner("a", &param.GroupTransferOwnerParam{GroupId: "g", NewOwnerId: "c"}))
	expectEvent("group_members_changed", "a", "b", "c")
	roles := &param.GroupSetAdminParam{GroupId: "g", RemoveAdminList: []string{"c", "b"}}
	if GroupService.SetAdmin("a", roles) == nil {
		t.Fatal("former owner changed roles")
	}
	requireDelivery(t, GroupService.SetAdmin("c", roles))
	expectEvent("group_members_changed", "a", "b", "c")
	if !GroupService.IsGroupAdmin("g", "c") || GroupService.IsGroupAdmin("g", "b") {
		t.Fatal("invalid permissions after transfer")
	}
	requireDelivery(t, GroupService.GroupDissolve("c", &param.GroupDissolveParam{GroupId: "g"}))
	expectEvent("group_dissolved", "a", "b", "c")
	for _, id := range []string{"a", "b", "c"} {
		assertClosed(id)
	}
	if len(probe.sent) > 0 {
		t.Fatal("unexpected events")
	}
}
