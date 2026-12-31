package service

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
)

func TestGroupMentionsIgnoreUntrustedFields(t *testing.T) {
	plain := `{"text":"@小乔 没有提醒"}`
	for _, tc := range []struct {
		scene  string
		raw    string
		target string
	}{
		{"user", plain, "b"},
		{"group", plain, "outside"},
		{"group", `{"text":"@小乔 没有提醒","\u006dentions":[{"id":"b","mentionType":"user"}]}`, ""},
	} {
		msg := &model.Message{SceneType: tc.scene, FromID: "a", Content: json.RawMessage(tc.raw)}
		var mentions []param.MessageMention
		if tc.target != "" {
			mentions = []param.MessageMention{{Id: tc.target, MentionType: "user"}}
		}
		raw, targets, err := textWithMentions(msg, mentions, []dao.ChatRecipient{{UserID: "b"}})
		requireDelivery(t, err)
		if string(raw) != plain || len(targets) > 0 {
			t.Errorf("unexpected %s message: %s", tc.scene, raw)
		}
	}
}

func TestGroupMentionUpgradeKeepsExistingChat(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.Exec("ALTER TABLE t_chat DROP COLUMN unread_mention_id").Error)
	requireDelivery(t, d.Omit("UnreadMentionID").Create(&model.Chat{
		ID: "3", UserID: "b", PeerID: "g", SessionID: "group_g", SceneType: "group",
		UnreadNum: 3, LastMsgID: "123", LastMsgContent: map[string]string{"id": "123"},
	}).Error)
	requireDelivery(t, d.AutoMigrate(&model.Chat{}))
	checkChat(t, "b", "g", 3, "123")
	chat, err := dao.ChatDao.GetChatByIdAndUserId(d, "b", "3")
	requireDelivery(t, err)
	if chat.UnreadMentionID != "" || chat.LastMsgID != "123" {
		t.Fatal("upgrade must keep the last message without inventing a mention")
	}
}

func TestGroupUnreadMentionsSurviveBatchAndPartialRead(t *testing.T) {
	d, makeItem := newBatchTest(t)
	read := func(user string) *model.Chat {
		t.Helper()
		chat, err := dao.ChatDao.GetChatByUserAndPeer(d, user, "g")
		requireDelivery(t, err)
		if chat == nil {
			t.Fatalf("missing chat for %s", user)
		}
		return chat
	}
	first := makeItem("a", "first")
	first.mentionTargets = map[string]bool{"b": true}
	second := makeItem("a", "second")
	second.mentionTargets = map[string]bool{"c": true}
	plain := makeItem("a", "plain")
	batch := []*delivery{first, second, plain}
	writeDeliveries(batch)
	for _, item := range batch {
		requireDelivery(t, item.err)
	}
	b, c := read("b"), read("c")
	if b.UnreadMentionID != first.result.ID || c.UnreadMentionID != second.result.ID || read("a").UnreadMentionID != "" {
		t.Fatal("wrong mention cursor per recipient")
	}
	// 批写测试临时模拟 MySQL 会话队列，执行已读 SQL 时还原底层 SQLite 方言。
	batchDialect := d.Dialector.(deadlockTestDialect)
	d.Dialector = batchDialect.Dialector
	for _, chat := range []*model.Chat{b, c} {
		requireDelivery(t, dao.ChatDao.ClearUnreadByIdAndUserId(d, chat.UserID, chat.ID, first.result.ID))
	}
	d.Dialector = batchDialect
	if read("b").UnreadMentionID != "" || read("b").UnreadNum != 2 || read("c").UnreadMentionID != second.result.ID {
		t.Fatal("receipt must clear only the displayed mention")
	}
	done, changed, err := dao.ChatDao.TryMarkRead(d, "c", c.ID, second.result.ID)
	requireDelivery(t, err)
	if !done || !changed || read("c").UnreadMentionID != "" || read("c").UnreadNum != 1 {
		t.Fatal("partial read must preserve later ordinary messages")
	}
	retry := makeItem("a", "first")
	retry.mentionTargets = first.mentionTargets
	next := makeItem("a", "new")
	next.mentionTargets = map[string]bool{"c": true}
	writeDeliveries([]*delivery{retry, next})
	requireDelivery(t, retry.err)
	requireDelivery(t, next.err)
	if read("b").UnreadMentionID != "" || read("c").UnreadMentionID != next.result.ID {
		t.Fatal("duplicate must not restore a previous mention")
	}
	requireDelivery(t, dao.ChatDao.ClearUnreadByIdAndUserId(d, "c", c.ID, ""))
	if read("c").UnreadMentionID != "" {
		t.Fatal("mark all read failed to clear mention")
	}
}

func TestGroupReadKeepsNewerMentionAcrossIDLengths(t *testing.T) {
	d := deliveryDB(t)
	for _, id := range []string{"99", "100"} {
		m := deliveryMessage(id)
		m.SessionID, m.SceneType, m.ToID = "group_g", "group", "g"
		requireDelivery(t, d.Create(m).Error)
	}
	requireDelivery(t, d.Create(&model.Chat{ID: "3", SessionID: "group_g", UserID: "b", PeerID: "g", SceneType: "group", UnreadNum: 2, UnreadMentionID: "100", LastMsgID: "100"}).Error)
	rows, err := dao.MessageDao.ListMessagesBySessionIDSinceMsgID(d, "group_g", "99", 1)
	requireDelivery(t, err)
	if len(rows) != 1 || rows[0].ID != "100" {
		t.Fatal("missing 100 after cursor 99")
	}
	rows, err = dao.MessageDao.ListMessagesBySessionIDSinceMsgID(d, "group_g", "100", 1)
	requireDelivery(t, err)
	if len(rows) != 0 {
		t.Fatal("received an old message after cursor 100")
	}
	requireDelivery(t, dao.ChatDao.ClearUnreadByIdAndUserId(d, "b", "3", "99"))
	next, err := dao.ChatDao.GetChatByIdAndUserId(d, "b", "3")
	requireDelivery(t, err)
	if next.UnreadNum != 1 || next.UnreadMentionID != "100" {
		t.Fatalf("read through 99 must preserve 100: unread=%d mention=%s", next.UnreadNum, next.UnreadMentionID)
	}
	requireDelivery(t, dao.ChatDao.ClearUnreadByIdAndUserId(d, "b", "3", "100"))
	next, err = dao.ChatDao.GetChatByIdAndUserId(d, "b", "3")
	requireDelivery(t, err)
	if next.UnreadNum != 0 || next.UnreadMentionID != "" {
		t.Fatal("failed to clear final read")
	}
}

func TestGroupMentionsDelivery(t *testing.T) {
	d := deliveryDB(t)
	for _, id := range []string{"a", "b", "c"} {
		requireDelivery(t, d.Create(&model.GroupMember{ID: id, GroupID: "g", UserID: id}).Error)
	}
	bus := &deliveryProbe{notified: make(chan struct{}, 1)}
	eventbus.GlobalBus = bus
	var input param.SendMessageToUserParam
	requireDelivery(t, json.Unmarshal([]byte(`{"sessionId":"group_g","msgType":"text","clientMsgId":"once",
 "content":{"text":"@小乔 @夏禾 你好","extra":{"n":999999999999999999},"mentions":[{"id":"fake"}]},
 "mentions":[{"id":"c","mentionType":"user"},{"id":"b","mentionType":"robot"},
 {"id":"c","mentionType":"user"},{"id":"a","mentionType":"user"},
 {"id":"outsider","mentionType":"user"},{"id":"b","mentionType":"user"}]}`), &input))
	sent, err := MessageService.SendMessage("a", &input)
	requireDelivery(t, err)
	pushed := bus.wait(t)[0].Data.Content.(*model.Message)
	input.Mentions = nil
	retry, err := MessageService.SendMessage("a", &input)
	requireDelivery(t, err)
	history, err := MessageService.MessageList("b", &param.MessageListParam{SessionId: "group_g", Limit: 100})
	requireDelivery(t, err)
	if len(history) != 1 {
		t.Fatalf("got %d messages", len(history))
	}
	for _, m := range []*model.Message{sent, pushed, retry, history[0]} {
		var body struct {
			Text     string
			Extra    struct{ N int64 }
			Mentions []param.MessageMention
		}
		requireDelivery(t, json.Unmarshal(m.Content, &body))
		want := []param.MessageMention{{Id: "c", MentionType: "user"}, {Id: "b", MentionType: "user"}}
		if m.ID != sent.ID || body.Text != "@小乔 @夏禾 你好" || body.Extra.N != 999999999999999999 || !slices.Equal(body.Mentions, want) {
			t.Fatalf("invalid message %s: %s", m.ID, m.Content)
		}
	}
	var forward param.ForwardMessageParam
	requireDelivery(t, json.Unmarshal([]byte(`{"toPeerInfo":[{"peerId":"g","peerSceneType":"group"}]}`), &forward))
	forward.Message = *sent
	requireDelivery(t, MessageService.ForwardMessage("a", &forward))
	forwarded := bus.wait(t)[1].Data.Content.(*model.Message)
	var body map[string]json.RawMessage
	requireDelivery(t, json.Unmarshal(forwarded.Content, &body))
	if body["mentions"] != nil || string(body["text"]) != `"@小乔 @夏禾 你好"` || body["extra"] == nil {
		t.Fatalf("forward: %s", forwarded.Content)
	}
}
