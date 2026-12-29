package service

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"gorm.io/gorm"
)

type deliveryProbe struct {
	eventbus.EventBus
	mu        sync.Mutex
	sent      []event.WsDataEvent
	failFirst bool
	notified  chan struct{}
}

func (b *deliveryProbe) Publish(input event.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, input.(event.WsDataEvent))
	if b.failFirst && len(b.sent) == 1 {
		return errors.New("temporary publish failure")
	}
	select {
	case b.notified <- struct{}{}:
	default:
	}
	return nil
}

func (b *deliveryProbe) wait(t *testing.T) []event.WsDataEvent {
	t.Helper()
	select {
	case <-b.notified:
	case <-time.After(2 * time.Second):
		t.Fatal("missing message event")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]event.WsDataEvent(nil), b.sent...)
}

func TestLookupAfterLostResponseOnlyReturnsOwnMessage(t *testing.T) {
	d := deliveryDB(t)
	requireDelivery(t, d.AutoMigrate(&model.Contacts{}))
	requireDelivery(t, d.Create(&model.Contacts{ID: "1", UserID: "b", PeerId: "a"}).Error)
	for _, id := range []string{"100", "101", "102"} {
		row := deliveryMessage(id)
		row.ClientMsgId = "local-" + id
		if id == "101" {
			row.FromID, row.ToID = "b", "a"
		}
		requireDelivery(t, d.Create(row).Error)
	}
	for _, id := range []string{"101", "102", "103"} {
		var req param.MessageListParam
		requireDelivery(t, json.Unmarshal([]byte(`{"sessionId":"user_a_b","clientMsgId":"local-`+id+`","limit":1}`), &req))
		matches, err := MessageService.MessageList("a", &req)
		requireDelivery(t, err)
		if id == "102" {
			if len(matches) != 1 || matches[0].ID != id {
				t.Errorf("expected own confirmed message %s", id)
			}
		} else if len(matches) != 0 {
			t.Errorf("unexpected lookup result for %s", id)
		}
	}
}

func TestConcurrentClientRetriesReturnOriginalMessage(t *testing.T) {
	d := deliveryDBAt(t, filepath.Join(t.TempDir(), "retry.db"))
	requireDelivery(t, d.AutoMigrate(&model.Contacts{}))
	requireDelivery(t, d.Create(&model.Contacts{ID: "friend", UserID: "b", PeerId: "a"}).Error)
	bus := &deliveryProbe{notified: make(chan struct{}, 1)}
	eventbus.GlobalBus = bus
	var input param.SendMessageToUserParam
	requireDelivery(t, json.Unmarshal([]byte(`{"sessionId":"user_a_b","msgType":"text","clientMsgId":"once-42","content":{"text":"hello"}}`), &input))

	type result struct {
		msg *model.Message
		err error
	}
	const n = 12
	responses := make(chan result, n)
	start := make(chan struct{})
	for range n {
		go func() { <-start; m, e := MessageService.SendMessage("a", &input); responses <- result{m, e} }()
	}
	close(start)
	ids := map[string]bool{}
	for range n {
		r := <-responses
		if r.err != nil {
			t.Error(r.err)
			continue
		}
		if r.msg.ClientMsgId != "once-42" || r.msg.ID == "" || r.msg.Status == "failed" {
			t.Errorf("unexpected response client=%q id=%q status=%q", r.msg.ClientMsgId, r.msg.ID, r.msg.Status)
		}
		ids[r.msg.ID] = true
	}
	events := bus.wait(t)
	if len(ids) != 1 || len(events) != 1 {
		t.Fatalf("received %d distinct ids and %d push events", len(ids), len(events))
	}
	first := events[0].Data
	if !ids[first.SeqId] || first.Content.(*model.Message).ClientMsgId != "once-42" {
		t.Fatalf("push did not match send response")
	}
	history, err := MessageService.MessageList("a", &param.MessageListParam{SessionId: "user_a_b", Limit: 100})
	requireDelivery(t, err)
	if len(history) != 1 || history[0].ClientMsgId != "once-42" || history[0].ID != first.SeqId {
		t.Fatal("message id not persisted in history")
	}
	checkChat(t, "b", "a", 4, first.SeqId)
}

func TestClientIDMigrationPreservesLegacyMessages(t *testing.T) {
	d := deliveryDB(t)
	for _, id := range []string{"100", "101"} {
		requireDelivery(t, d.Create(deliveryMessage(id)).Error)
	}
	requireDelivery(t, d.Migrator().DropIndex(&model.Message{}, "idx_message_client"))
	requireDelivery(t, d.Exec("ALTER TABLE t_message DROP COLUMN client_msg_id").Error)
	requireDelivery(t, d.AutoMigrate(&model.Message{}))
	requireDelivery(t, d.Create(deliveryMessage("102")).Error)
	var count int64
	requireDelivery(t, d.Model(&model.Message{}).Where("client_msg_id IS NULL AND session_id = ?", "user_a_b").Count(&count).Error)
	if count != 3 || !d.Migrator().HasIndex(&model.Message{}, "idx_message_client") {
		t.Fatalf("legacy migration lost rows or the client ID index: %d rows", count)
	}
}

func TestClientIDScopeAndLegacyMessages(t *testing.T) {
	d := deliveryDB(t)
	for _, pair := range [][2]string{{"a", "b"}, {"b", "a"}, {"a", "c"}} {
		m := deliveryMessage("")
		m.FromID, m.ToID = pair[0], pair[1]
		if m.ToID == "c" {
			m.SessionID = "user_a_c"
		}
		m.ClientMsgId = "same"
		_, err := MessageService.SendMessageToSession(m.FromID, m)
		requireDelivery(t, err)
	}
	for range 2 {
		_, err := MessageService.SendMessageToSession("a", deliveryMessage(""))
		requireDelivery(t, err)
	}
	var rows []model.Message
	requireDelivery(t, d.Find(&rows).Error)
	if len(rows) != 5 {
		t.Fatalf("expected 5 distinct sends, got %d", len(rows))
	}
	var keyed int
	for _, m := range rows {
		if m.ClientMsgId == "same" {
			keyed++
		}
	}
	if keyed != 3 {
		t.Fatalf("found %d scoped sends", keyed)
	}
}

func TestFailedPushRetriesOnlyEvent(t *testing.T) {
	d := deliveryDB(t)
	bus := &deliveryProbe{failFirst: true, notified: make(chan struct{}, 1)}
	eventbus.GlobalBus = bus
	msg, err := MessageService.SendMessageToSession("a", deliveryMessage(""))
	requireDelivery(t, err)
	events := bus.wait(t)
	if len(events) != 2 || events[0].Data.SeqId != msg.ID || events[1].Data.SeqId != msg.ID {
		t.Fatalf("unexpected publish attempts: %v", events)
	}
	var n int64
	requireDelivery(t, d.Model(&model.Message{}).Count(&n).Error)
	if n != 1 {
		t.Fatalf("found %d messages", n)
	}
	checkChat(t, "b", "a", 4, msg.ID)
}

func TestSQLiteMarkReadWaitsForDelivery(t *testing.T) {
	d := deliveryDBAt(t, filepath.Join(t.TempDir(), "queue.db"))
	pool, err := d.DB()
	requireDelivery(t, err)
	pool.SetMaxOpenConns(2)
	conn, err := pool.Conn(t.Context())
	requireDelivery(t, err)
	_, err = conn.ExecContext(t.Context(), "PRAGMA busy_timeout=10")
	requireDelivery(t, err)
	requireDelivery(t, d.Exec("PRAGMA busy_timeout=10").Error)
	requireDelivery(t, conn.Close())

	locked, release := make(chan struct{}), make(chan struct{})
	requireDelivery(t, d.Callback().Create().After("gorm:create").Register("test:hold_message", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_message" {
			close(locked)
			<-release
		}
	}))
	sent := make(chan error, 1)
	go func() { _, e := MessageService.SendMessageToSession("a", deliveryMessage("910")); sent <- e }()
	select {
	case <-locked:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("send not started")
	}
	read := make(chan error, 1)
	go func() { read <- ChatService.MarkRead("b", &param.ChatMarkReadParam{ChatId: "2", LastReadId: "909"}) }()
	time.Sleep(60 * time.Millisecond)
	close(release)
	sendErr, readErr := <-sent, <-read
	requireDelivery(t, sendErr)
	requireDelivery(t, readErr)
	checkChat(t, "b", "a", 1, "910")
}
