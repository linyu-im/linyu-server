package dao

import (
	"github.com/glebarez/sqlite"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"testing"
)

func TestGroupDeliverySnapshot(t *testing.T) {
	d, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	check(err)
	pool, e := d.DB()
	check(e)
	defer pool.Close()
	check(d.AutoMigrate(&model.Chat{}, &model.GroupMember{}))
	utils.InitSnowflake()
	for _, uid := range []string{"a", "b", "former"} {
		check(d.Create(&model.GroupMember{ID: uid, UserID: uid, GroupID: "1"}).Error)
		check(d.Create(&model.Chat{ID: uid, UserID: uid, SessionID: "group_1", PeerID: "1", UnreadNum: 4}).Error)
	}
	check(d.Delete(&model.GroupMember{}, "id = ?", "former").Error)
	members, hints, e := GroupMemberDao.deliveryRows(d, "1", "group_1")
	check(e)
	if len(members) != 2 || hints["a"] != "a" || hints["b"] != "b" {
		t.Fatalf("unexpected membership: %v %v", members, hints)
	}
	recipients := []ChatRecipient{{UserID: "a", ChatID: hints["a"], Incoming: 1}, {UserID: "b", ChatID: hints["b"], Incoming: 1}}
	send := func(id string) {
		check(d.Transaction(func(tx *gorm.DB) error {
			return ChatDao.ApplyMessage(tx, &model.Message{ID: id, SessionID: "group_1", SceneType: "group"}, recipients)
		}))
	}
	send("101")
	check(d.Unscoped().Delete(&model.Chat{}, "id = ?", "b").Error)
	check(d.Create(&model.Chat{ID: "replacement", UserID: "b", SessionID: "group_1", UnreadNum: 1}).Error)
	send("102")
	var rows []model.Chat
	check(d.Order("user_id").Find(&rows).Error)
	if len(rows) != 3 || rows[0].UnreadNum != 6 || rows[1].UnreadNum != 2 || rows[2].UnreadNum != 4 || rows[1].LastMsgID != "102" {
		t.Fatalf("replacement double counted or lost: %+v", rows)
	}
	check(d.Unscoped().Delete(&model.Chat{}, "id = ?", "replacement").Error)
	send("103")
	rows = nil
	check(d.Order("user_id").Find(&rows).Error)
	if len(rows) != 3 || rows[0].UnreadNum != 7 || rows[1].UnreadNum != 1 || rows[1].LastMsgID != "103" {
		t.Fatalf("failed to recreate deleted chat: %+v", rows)
	}
}
