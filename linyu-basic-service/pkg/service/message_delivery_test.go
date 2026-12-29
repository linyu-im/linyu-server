package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db/cache"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func requireDelivery(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func deliveryDB(t *testing.T) *gorm.DB {
	t.Helper()
	return deliveryDBAt(t, ":memory:")
}

func deliveryDBAt(t *testing.T, path string) *gorm.DB {
	t.Helper()
	d, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	requireDelivery(t, err)
	sqlDB, err := d.DB()
	requireDelivery(t, err)
	if path == ":memory:" {
		sqlDB.SetMaxOpenConns(1)
	}
	oldDB, oldCache, oldBus := db.RDB, db.CacheDB, eventbus.GlobalBus
	db.RDB, db.CacheDB, eventbus.GlobalBus = d, cache.NewOtterClient(), eventbus.NewLocalEventBus()
	t.Cleanup(func() {
		db.RDB, db.CacheDB, eventbus.GlobalBus = oldDB, oldCache, oldBus
		sqlDB.Close()
	})
	utils.InitSnowflake()
	requireDelivery(t, d.AutoMigrate(&model.Chat{}, &model.Message{}, &model.MessageSessionLock{}, &model.GroupMember{}))
	requireDelivery(t, d.Create(&[]model.Chat{
		{ID: "1", UserID: "a", PeerID: "b", SessionID: "user_a_b", SceneType: "user", UnreadNum: 2},
		{ID: "2", UserID: "b", PeerID: "a", SessionID: "user_a_b", SceneType: "user", UnreadNum: 3},
	}).Error)
	return d
}

func deliveryMessage(id string) *model.Message {
	return &model.Message{ID: id, SessionID: "user_a_b", FromID: "a", ToID: "b", SceneType: "user", MsgType: "text", FromType: "user", Content: json.RawMessage(`{"text":"hello"}`)}
}

func checkChat(t *testing.T, userID, peerID string, unread int, preview string) {
	t.Helper()
	row, err := dao.ChatDao.GetChatByUserAndPeer(db.RDB, userID, peerID)
	requireDelivery(t, err)
	if row == nil {
		t.Fatalf("missing chat %s/%s", userID, peerID)
	}
	if row.UnreadNum != unread {
		t.Errorf("unread for %s: got %d want %d", userID, row.UnreadNum, unread)
	}
	if preview == "" {
		if row.LastMsgContent != nil {
			t.Errorf("unexpected preview for %s", userID)
		}
		return
	}
	last, ok := row.LastMsgContent.(map[string]any)
	if !ok || last["id"] != preview {
		t.Errorf("preview for %s: got %v want %s", userID, last["id"], preview)
	}
}

func TestMessageFailureRollsBackAllChats(t *testing.T) {
	for _, failure := range []struct{ name, trigger string }{
		{"message", "BEFORE INSERT ON t_message"},
		{"sender", "BEFORE UPDATE ON t_chat WHEN OLD.user_id='a'"},
		{"recipient", "BEFORE UPDATE ON t_chat WHEN OLD.user_id='b'"},
	} {
		t.Run(failure.name, func(t *testing.T) {
			d := deliveryDB(t)
			requireDelivery(t, d.Exec("CREATE TRIGGER fail "+failure.trigger+" BEGIN SELECT RAISE(ABORT,'test failure'); END").Error)
			_, err := MessageService.SendMessageToSession("a", deliveryMessage("110"))
			if err == nil {
				t.Error("send succeeded despite failed write")
			}
			var n int64
			requireDelivery(t, d.Model(&model.Message{}).Count(&n).Error)
			if n != 0 {
				t.Errorf("%d messages left after failed send", n)
			}
			checkChat(t, "a", "b", 2, "")
			checkChat(t, "b", "a", 3, "")
		})
	}
}

func TestDesktopActiveSessionRequiresReadConfirmation(t *testing.T) {
	deliveryDB(t)
	requireDelivery(t, db.CacheDB.SAdd(fmt.Sprintf(constant.RedisKey.UserOnline, "b"), 0, "desktop"))
	requireDelivery(t, ChatService.SetActiveSession("b", "desktop", []string{"user_a_b"}))
	for _, id := range []string{"120", "121"} {
		_, err := MessageService.SendMessageToSession("a", deliveryMessage(id))
		requireDelivery(t, err)
	}
	checkChat(t, "b", "a", 5, "121")
	requireDelivery(t, ChatService.MarkRead("b", &param.ChatMarkReadParam{ChatId: "2", LastReadId: "120"}))
	checkChat(t, "b", "a", 1, "121")
	checkChat(t, "a", "b", 2, "121")
}

func TestMobileActiveSessionClearsUnreadAndPreservesSenderCount(t *testing.T) {
	deliveryDB(t)
	requireDelivery(t, db.CacheDB.SAdd(fmt.Sprintf(constant.RedisKey.UserOnline, "b"), 0, "mobile"))
	requireDelivery(t, ChatService.SetActiveSession("b", "mobile", []string{"user_a_b"}))
	_, err := MessageService.SendMessageToSession("a", deliveryMessage("120"))
	requireDelivery(t, err)
	checkChat(t, "a", "b", 2, "120")
	checkChat(t, "b", "a", 0, "120")
}

func TestChatMigrationPreservesExistingUnreadAndPreview(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.Exec("ALTER TABLE t_chat DROP COLUMN last_msg_id").Error)
	requireDelivery(t, d.Exec("UPDATE t_chat SET last_msg_content = ? WHERE id = ?", `{"id":"119"}`, "2").Error)
	requireDelivery(t, d.AutoMigrate(&model.Chat{}))
	checkChat(t, "b", "a", 3, "119")
	_, err := MessageService.SendMessageToSession("a", deliveryMessage("120"))
	requireDelivery(t, err)
	checkChat(t, "b", "a", 4, "120")
}

func TestLateMessageCountsWithoutReplacingNewerPreview(t *testing.T) {
	deliveryDB(t)
	for _, id := range []string{"201", "200"} {
		_, err := MessageService.SendMessageToSession("a", deliveryMessage(id))
		requireDelivery(t, err)
	}
	checkChat(t, "a", "b", 2, "201")
	checkChat(t, "b", "a", 5, "201")
}

func TestLateReadOnlyClearsThroughDisplayedMessage(t *testing.T) {
	deliveryDB(t)
	for _, id := range []string{"200", "201"} {
		_, err := MessageService.SendMessageToSession("a", deliveryMessage(id))
		requireDelivery(t, err)
	}
	var p param.ChatMarkReadParam
	requireDelivery(t, json.Unmarshal([]byte(`{"chatId":"2","lastReadId":"200"}`), &p))
	requireDelivery(t, ChatService.MarkRead("b", &p))
	checkChat(t, "b", "a", 1, "201")
	requireDelivery(t, ChatService.MarkRead("b", &param.ChatMarkReadParam{ChatId: "2"}))
	requireDelivery(t, ChatService.MarkRead("b", &p))
	checkChat(t, "b", "a", 0, "201")
}

func TestGroupDeliveryRollsBackOnMemberWriteFailure(t *testing.T) {
	d := deliveryDB(t)
	for _, id := range []string{"a", "b", "c"} {
		requireDelivery(t, d.Create(&model.GroupMember{ID: id, GroupID: "g", UserID: id}).Error)
	}
	msg := deliveryMessage("301")
	msg.SceneType, msg.ToID, msg.SessionID = "group", "g", "group_g"
	requireDelivery(t, d.Exec("CREATE TRIGGER fail BEFORE INSERT ON t_chat WHEN NEW.user_id='c' BEGIN SELECT RAISE(ABORT,'member failure'); END").Error)
	if _, err := MessageService.SendMessageToSession("a", msg); err == nil {
		t.Error("group send ignored member failure")
	}
	var count int64
	requireDelivery(t, d.Model(&model.Chat{}).Where("session_id = ?", "group_g").Count(&count).Error)
	if count != 0 {
		t.Errorf("%d chats left after group write failure", count)
	}
	requireDelivery(t, d.Model(&model.Message{}).Count(&count).Error)
	if count != 0 {
		t.Errorf("%d messages left after group write failure", count)
	}
}

func TestConcurrentMessagesKeepAllUnread(t *testing.T) {
	deliveryDBAt(t, filepath.Join(t.TempDir(), "concurrent.db"))
	const n = 10
	done := make(chan error, n)
	start := make(chan struct{})
	for i := range n {
		go func() {
			<-start
			_, err := MessageService.SendMessageToSession("a", deliveryMessage(fmt.Sprint(400+i)))
			done <- err
		}()
	}
	close(start)
	for range n {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	checkChat(t, "a", "b", 2, "409")
	checkChat(t, "b", "a", 13, "409")
}

func TestGeneratedIDsFollowSessionCommitOrder(t *testing.T) {
	d := deliveryDBAt(t, filepath.Join(t.TempDir(), "ordered.db"))
	const n = 20
	start := make(chan struct{})
	done := make(chan error, n)
	for range n {
		go func() {
			<-start
			_, err := MessageService.SendMessageToSession("a", deliveryMessage(""))
			done <- err
		}()
	}
	close(start)
	for range n {
		requireDelivery(t, <-done)
	}
	var ids []string
	requireDelivery(t, d.Model(&model.Message{}).Order("rowid").Pluck("id", &ids).Error)
	if len(ids) != n {
		t.Fatalf("committed %d messages, want %d", len(ids), n)
	}
	last := ""
	for _, id := range ids {
		if id <= last {
			t.Fatalf("sync after %q would miss later commit %q", last, id)
		}
		last = id
	}
}

func TestGroupDeliveryAcrossBatches(t *testing.T) {
	d := deliveryDB(t)
	members := []model.GroupMember{{ID: "a", GroupID: "g", UserID: "a"}}
	for i := range 502 {
		id := fmt.Sprint(i)
		members = append(members, model.GroupMember{ID: id, GroupID: "g", UserID: id})
	}
	requireDelivery(t, d.CreateInBatches(members, 100).Error)
	requireDelivery(t, db.CacheDB.SAdd(fmt.Sprintf(constant.RedisKey.UserOnline, "0"), 0, "desktop"))
	requireDelivery(t, ChatService.SetActiveSession("0", "desktop", []string{"group_g"}))
	for _, id := range []string{"501", "502"} {
		msg := deliveryMessage(id)
		msg.SceneType, msg.ToID, msg.SessionID = "group", "g", "group_g"
		_, err := MessageService.SendMessageToSession("a", msg)
		requireDelivery(t, err)
	}
	checkChat(t, "a", "g", 0, "502")
	checkChat(t, "0", "g", 2, "502")
	var n int64
	requireDelivery(t, d.Model(&model.Chat{}).Where("session_id = ? AND unread_num=2 AND last_msg_id=?", "group_g", "502").Count(&n).Error)
	if n != 502 {
		t.Errorf("want 502 other members, got %d", n)
	}
}
