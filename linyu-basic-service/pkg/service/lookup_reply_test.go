package service

import (
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"testing"
)

func TestLookupRecoveryOnlyCopiesVerifiedQuery(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Contacts{}))
	requireDelivery(t, d.Create(&model.Contacts{ID: "1", UserID: "b", PeerId: "a"}).Error)
	row := deliveryMessage("110")
	row.ClientMsgId = "own"
	requireDelivery(t, d.Create(row).Error)
	calls := 0
	var copy []*model.Message
	s := messageService{TryHistoryReply: func(user, key string, page any) {
		if user != "a" || key != "window:1:test" {
			t.Fatal("incorrect reply routing")
		}
		calls++
		copy = page.([]*model.Message)
	}}
	p := &param.MessageListParam{SessionId: "user_a_b", ClientMsgId: "absent", Limit: 1, RecoveryKey: "window:1:test"}
	res, err := s.MessageList("a", p)
	requireDelivery(t, err)
	if calls != 1 || res == nil || copy == nil || len(res) != 0 || len(copy) != 0 {
		t.Fatal("verified empty lookup must be returned as [] over both transports")
	}
	p.ClientMsgId = "own"
	res, err = s.MessageList("a", p)
	requireDelivery(t, err)
	if calls != 2 || len(copy) != 1 || len(res) != 1 || copy[0] != res[0] || copy[0].ID != "110" {
		t.Fatal("expected exactly one matching message")
	}
	p.SessionId = "group_unknown"
	if _, err := s.MessageList("a", p); err == nil || calls != 2 {
		t.Fatal("membership failure cannot be reported as a miss")
	}
	p.SessionId = "user_a_b"
	p.RecoveryKey = ""
	_, err = s.MessageList("a", p)
	requireDelivery(t, err)
	if calls != 2 {
		t.Fatal("ordinary lookups should not push")
	}
	p.RecoveryKey = "window:1:test"
	requireDelivery(t, d.Migrator().DropTable(&model.Message{}))
	if _, err := s.MessageList("a", p); err == nil || calls != 2 {
		t.Fatal("database failure cannot be reported as a miss")
	}
}
