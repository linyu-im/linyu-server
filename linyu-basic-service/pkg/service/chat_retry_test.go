package service

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"gorm.io/gorm"
)

// 保留 SQLite 的真实事务回滚，只替换方言名并在写入后注入驱动错误。
type deadlockTestDialect struct{ gorm.Dialector }

func (deadlockTestDialect) Name() string { return "mysql" }

func TestMySQLDeadlockRetryGetsFreshMessage(t *testing.T) {
	for _, id := range []string{"", "301"} {
		t.Run("id-"+id, func(t *testing.T) {
			d := deliveryDB(t)
			d.Dialector = deadlockTestDialect{d.Dialector}
			bus := &deliveryProbe{notified: make(chan struct{}, 1)}
			eventbus.GlobalBus = bus
			now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			d.NowFunc = func() time.Time { return now }
			locks := 0
			var attempts []model.Message
			requireDelivery(t, d.Callback().Create().After("gorm:create").Register("test:deadlock", func(tx *gorm.DB) {
				switch tx.Statement.Table {
				case "t_message_session_lock":
					locks++
				case "t_message":
					attempts = append(attempts, *tx.Statement.Dest.(*model.Message))
					if len(attempts) == 1 {
						now = now.Add(time.Second)
						tx.AddError(fmt.Errorf("wrapped: %w", &mysql.MySQLError{Number: 1213}))
					}
				}
			}))
			msg := deliveryMessage(id)
			msg.ClientMsgId = "one-request"
			got, err := MessageService.SendMessageToSession("a", msg)
			requireDelivery(t, err)
			if len(attempts) != 2 || locks != 2 {
				t.Fatalf("got %d attempts and %d locks", len(attempts), locks)
			}
			if id == "" && got.ID <= attempts[0].ID || id != "" && got.ID != id {
				t.Errorf("IDs %q %q explicit=%q", attempts[0].ID, got.ID, id)
			}
			if !got.CreatedAt.ToTime().After(attempts[0].CreatedAt.ToTime()) || !got.UpdatedAt.ToTime().After(attempts[0].UpdatedAt.ToTime()) {
				t.Error("retry retained timestamps from the aborted write")
			}
			if got.ID != msg.ID || got.ID != attempts[1].ID {
				t.Fatal("wrong response ID")
			}
			var rows []model.Message
			requireDelivery(t, d.Find(&rows).Error)
			if len(rows) != 1 || rows[0].ID != got.ID {
				t.Fatal("expected exactly the committed message")
			}
			events := bus.wait(t)
			if len(events) != 1 || events[0].Data.SeqId != got.ID {
				t.Fatal("expected one push after commit")
			}
			checkChat(t, "b", "a", 4, got.ID)
		})
	}
}

func TestChatWriteOnlyRetriesMySQLDeadlocks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mysql bool
		err   error
		want  int
	}{
		{"bounded", true, &mysql.MySQLError{Number: 1213}, 3},
		{"lockTimeout", true, &mysql.MySQLError{Number: 1205}, 1},
		{"connection", true, errors.New("connection lost"), 1},
		{"sqlite", false, &mysql.MySQLError{Number: 1213}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := deliveryDB(t)
			if tc.mysql {
				d.Dialector = deadlockTestDialect{d.Dialector}
			}
			calls := 0
			err := chatWrite(func(tx *gorm.DB) error { calls++; return tc.err })
			if !errors.Is(err, tc.err) || calls != tc.want {
				t.Errorf("calls %d want %d, error %v", calls, tc.want, err)
			}
		})
	}
}
