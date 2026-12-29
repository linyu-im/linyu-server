package service

import (
	"database/sql"
	"testing"

	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"gorm.io/gorm"
)

func TestMySQLMarkReadReleasesRowBeforeReturningToCaller(t *testing.T) {
	d := deliveryDB(t)
	d.Dialector = deadlockTestDialect{d.Dialector}
	updates := 0
	requireDelivery(t, d.Callback().Update().After("gorm:update").Register("test:check_read_lock", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_chat" {
			updates++
			if _, held := tx.Statement.ConnPool.(*sql.Tx); held {
				t.Error("read acknowledgement still holds transaction after UPDATE")
			}
		}
	}))
	requireDelivery(t, ChatService.MarkRead("a", &param.ChatMarkReadParam{ChatId: "1"}))
	requireDelivery(t, ChatService.MarkRead("b", &param.ChatMarkReadParam{ChatId: "2", LastReadId: "100"}))
	if updates != 2 {
		t.Errorf("got %d updates", updates)
	}
}

func TestMySQLMarkReadRechecksConcurrentDelivery(t *testing.T) {
	d := deliveryDB(t)
	for _, id := range []string{"110", "120"} {
		_, err := MessageService.SendMessageToSession("a", deliveryMessage(id))
		requireDelivery(t, err)
	}
	d.Dialector = deadlockTestDialect{d.Dialector}
	raced := false
	requireDelivery(t, d.Callback().Update().Before("gorm:update").Register("test:new_arrival", func(tx *gorm.DB) {
		if tx.Statement.Table != "t_chat" || raced {
			return
		}
		if _, held := tx.Statement.ConnPool.(*sql.Tx); held {
			t.Error("snapshot path holds transaction")
			return
		}
		raced = true
		requireDelivery(t, d.Create(deliveryMessage("130")).Error)
		requireDelivery(t, d.Exec("UPDATE t_chat SET last_msg_id='130',unread_num=unread_num+1 WHERE id='2'").Error)
	}))
	read := func(user, id string) {
		t.Helper()
		requireDelivery(t, ChatService.MarkRead(user, &param.ChatMarkReadParam{ChatId: "2", LastReadId: id}))
	}
	check := func(want int) {
		t.Helper()
		var c model.Chat
		requireDelivery(t, d.First(&c, "id=?", "2").Error)
		if c.UnreadNum != want {
			t.Fatalf("unread=%d, want %d", c.UnreadNum, want)
		}
	}
	read("b", "110")
	if !raced {
		t.Fatal("did not exercise snapshot conflict")
	}
	check(2)
	read("a", "130")
	check(2)
	read("b", "120")
	check(1)
	read("b", "110")
	check(1)
	read("b", "130")
	check(0)
}
