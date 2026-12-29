package service

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db/cache"
	"gorm.io/gorm"
)

func TestSessionWaitsBeforeStartingAnotherTransaction(t *testing.T) {
	d := deliveryDBAt(t, filepath.Join(t.TempDir(), "session.db"))
	d.Dialector = deadlockTestDialect{d.Dialector}
	pool, err := d.DB()
	requireDelivery(t, err)
	entered := make(chan string, 3)
	release := make(chan struct{})
	abort := errors.New("abort before write")
	requireDelivery(t, d.Callback().Create().Before("gorm:create").Register("test:hold_session", func(tx *gorm.DB) {
		if lock, ok := tx.Statement.Dest.(*model.MessageSessionLock); ok {
			entered <- lock.SessionID
			<-release
			tx.AddError(abort)
		}
	}))
	done := make(chan error, 3)
	send := func(peer string) {
		msg := deliveryMessage("")
		msg.ToID = peer
		msg.SessionID = "user_a_" + peer
		_, err := MessageService.SendMessageToSession("a", msg)
		done <- err
	}
	go send("b")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("first transaction did not start")
	}
	go send("b")
	go send("c")
	select {
	case id := <-entered:
		if id != "user_a_c" {
			t.Errorf("second transaction started for blocked session %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Error("independent session blocked")
	}
	select {
	case id := <-entered:
		t.Errorf("unexpected concurrent transaction for %s", id)
	case <-time.After(100 * time.Millisecond):
	}
	if got := pool.Stats().InUse; got != 2 {
		t.Errorf("two sessions should hold two connections, got %d", got)
	}
	close(release)
	for range 3 {
		select {
		case err := <-done:
			if !errors.Is(err, abort) {
				t.Errorf("got %v, want injected failure", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("failed write did not release session")
		}
	}
	deliveryQueues.Lock()
	left := len(deliveryQueues.bySession)
	deliveryQueues.Unlock()
	if left != 0 {
		t.Fatalf("retained %d inactive queues", left)
	}
}

func TestGroupMembershipQueryFailureReleasesSlot(t *testing.T) {
	d, _ := newBatchTest(t)
	cause := errors.New("membership lookup unavailable")
	requireDelivery(t, d.Callback().Query().Before("gorm:query").Register("test:fail_members", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_group_member" {
			tx.AddError(cause)
		}
	}))
	got, err := MessageService.SendMessage("a", &param.SendMessageToUserParam{SessionId: "group_g", MsgType: "text", Content: deliveryMessage("").Content})
	if !errors.Is(err, cause) || got != nil {
		t.Fatalf("lookup failed but returned message %v, error %v", got, err)
	}
	deliveryQueues.Lock()
	pending := deliveryQueues.bySession["group_g"]
	deliveryQueues.Unlock()
	if pending != nil {
		t.Fatal("lookup failure left a queue behind")
	}
	var previews int64
	requireDelivery(t, d.Model(&model.Chat{}).Where("session_id=?", "group_g").Count(&previews).Error)
	if previews != 0 {
		t.Fatal("lookup failure wrote a rejected-message preview")
	}
}

func TestGroupBatchCombinesDifferentUnreadCounts(t *testing.T) {
	d, makeItem := newBatchTest(t)
	seed := makeItem("a", "seed")
	writeDeliveries([]*delivery{seed})
	requireDelivery(t, seed.err)
	updates := 0
	requireDelivery(t, d.Callback().Update().After("gorm:update").Register("test:chat_updates", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_chat" {
			updates++
		}
	}))
	a, b, c := makeItem("a", "1"), makeItem("a", "2"), makeItem("b", "3")
	writeDeliveries([]*delivery{a, b, c})
	for _, v := range []*delivery{a, b, c} {
		requireDelivery(t, v.err)
	}
	if updates != 1 {
		t.Errorf("want one combined preview and unread update, got %d", updates)
	}
	checkChat(t, "a", "g", 1, c.result.ID)
	checkChat(t, "b", "g", 3, c.result.ID)
	checkChat(t, "c", "g", 4, c.result.ID)
}

func TestLateGroupMessageDoesNotRewindPreviewOrTimestamp(t *testing.T) {
	d, makeItem := newBatchTest(t)
	seed := makeItem("c", "seed")
	writeDeliveries([]*delivery{seed})
	requireDelivery(t, seed.err)
	before, err := dao.ChatDao.GetChatByUserAndPeer(d, "b", "g")
	requireDelivery(t, err)
	item := makeItem("a", "late")
	item.message.ID = "123"
	for i := range item.recipients {
		item.recipients[i].Active = item.recipients[i].UserID == "c"
	}
	requireDelivery(t, dao.ChatDao.ApplyMessage(d, item.message, item.recipients))
	after, err := dao.ChatDao.GetChatByUserAndPeer(d, "b", "g")
	requireDelivery(t, err)
	if after.LastMsgID != seed.result.ID || !before.UpdatedAt.ToTime().Equal(after.UpdatedAt.ToTime()) {
		t.Fatalf("late message changed preview ID or timestamp: %v", after)
	}
	checkChat(t, "a", "g", 1, seed.result.ID)
	checkChat(t, "b", "g", 2, seed.result.ID)
	checkChat(t, "c", "g", 0, seed.result.ID)
}

type activityChecks struct {
	cache.Cache
	seen chan struct{}
}

func (c activityChecks) SMembers(key string) ([]string, error) {
	c.seen <- struct{}{}
	return c.Cache.SMembers(key)
}

func TestGroupPreparesNextBatchDuringWrite(t *testing.T) {
	d, _ := newBatchTest(t)
	// 保留一个实际预查占位，模拟队列正在处理尚未结束的事务。
	block := acquireWriter("group_g")
	block.writer <- struct{}{}
	n := cap(block.slots)
	if n != 16 || cap(block.ready) != n {
		t.Fatal("unexpected group pipeline capacity")
	}
	// 成员查询允许合并，但每次发送仍要独立读取另两个成员的活跃状态。
	checks := make(chan struct{}, 6*n)
	db.CacheDB = activityChecks{db.CacheDB, checks}
	firstBatch := 0
	requireDelivery(t, d.Callback().Create().After("gorm:create").Register("test:first_batch", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_message" && firstBatch == 0 {
			firstBatch = int(tx.RowsAffected)
		}
	}))
	done := make(chan error, 3*n)
	for range 3 * n {
		go func() {
			m := deliveryMessage("")
			m.SessionID, m.ToID, m.SceneType = "group_g", "g", "group"
			_, err := MessageService.SendMessageToSession("a", m)
			done <- err
		}()
	}
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
wait:
	for i := 0; i < 2*(2*n-1); i++ {
		select {
		case <-checks:
		case <-timeout.C:
			t.Errorf("only %d activity checks before writer resumed, want %d", i, 2*(2*n-1))
			break wait
		}
	}
	select {
	case <-checks:
		t.Error("preparation continued past bounded queue")
	case <-time.After(50 * time.Millisecond):
	}
	<-block.writer
	block.release("group_g")
	for range 3 * n {
		select {
		case err := <-done:
			requireDelivery(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("group writer did not drain")
		}
	}
	if firstBatch <= n || firstBatch > 2*n {
		t.Errorf("first batch contained %d rows, want more than %d and at most %d", firstBatch, n, 2*n)
	}
	deliveryQueues.Lock()
	remaining := len(deliveryQueues.bySession)
	deliveryQueues.Unlock()
	if remaining != 0 {
		t.Fatal("pending queue leaked")
	}
}

func TestGroupMembersOnlyShareFutureRead(t *testing.T) {
	d, _ := newBatchTest(t)
	synctest.Test(t, func(t *testing.T) {
		firstRead, resume := make(chan struct{}), make(chan struct{})
		reads := 0
		requireDelivery(t, d.Callback().Query().After("gorm:query").Register("test:read_snapshot", func(tx *gorm.DB) {
			if tx.Statement.Table == "t_group_member" {
				reads++
				if reads == 1 {
					close(firstRead)
					<-resume
				}
			}
		}))
		q := acquireWriter("group_g")
		defer q.release("group_g")
		read := func(user string) <-chan error {
			done := make(chan error, 1)
			go func() {
				msg := &model.Message{SessionID: "group_g", SceneType: "group"}
				_, err := ChatService.messageRecipients(user, msg, q.sessionWriter)
				done <- err
			}()
			return done
		}
		earlier := read("a")
		<-firstRead
		requireDelivery(t, d.Where("group_id = ? AND user_id = ?", "g", "a").Delete(&model.GroupMember{}).Error)
		removed, valid, other := read("a"), read("b"), read("c")
		synctest.Wait()
		close(resume)
		requireDelivery(t, <-earlier)
		if err := <-removed; !errors.Is(err, errInvalidGroupMember) {
			t.Fatalf("stale membership authorized: %v", err)
		}
		requireDelivery(t, <-valid)
		requireDelivery(t, <-other)
		if reads != 2 {
			t.Fatalf("got %d reads for two cohorts, want 2", reads)
		}
		requireDelivery(t, <-read("c"))
		if reads != 3 {
			t.Fatal("reused a completed lookup")
		}
	})
}

func TestSendGroupChecksMembershipOnce(t *testing.T) {
	d, _ := newBatchTest(t)
	queries := 0
	requireDelivery(t, d.Callback().Query().After("gorm:query").Register("test:members", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_group_member" {
			queries++
		}
	}))
	send := func(user string) *model.Message {
		t.Helper()
		got, err := MessageService.SendMessage(user, &param.SendMessageToUserParam{SessionId: "group_g", MsgType: "text", Content: deliveryMessage("").Content})
		requireDelivery(t, err)
		return got
	}
	if got := send("a"); got.Status == "failed" || got.ID == "" || queries != 1 {
		t.Errorf("member status=%q reads=%d", got.Status, queries)
	}
	requireDelivery(t, d.Where("group_id = ? AND user_id = ?", "g", "a").Delete(&model.GroupMember{}).Error)
	if got := send("a"); got.Status != "failed" || got.FailReason != "param.error" {
		t.Error("former member should receive original failed response")
	}
	var rows int64
	requireDelivery(t, d.Model(&model.Message{}).Count(&rows).Error)
	if rows != 1 {
		t.Fatal("unauthorized group write")
	}
}

func newBatchTest(t *testing.T) (*gorm.DB, func(string, string) *delivery) {
	t.Helper()
	d := deliveryDB(t)
	d.Dialector = deadlockTestDialect{d.Dialector}
	for _, id := range []string{"a", "b", "c"} {
		requireDelivery(t, d.Create(&model.GroupMember{ID: id, GroupID: "g", UserID: id}).Error)
	}
	return d, func(user, key string) *delivery {
		t.Helper()
		msg := deliveryMessage("")
		msg.FromID, msg.SessionID, msg.SceneType, msg.ToID, msg.ClientMsgId = user, "group_g", "group", "g", key
		targets, err := ChatService.messageRecipients(user, msg, nil)
		requireDelivery(t, err)
		return &delivery{userID: user, message: msg, recipients: targets}
	}
}

func TestGroupBatchRollsBackThenIsolatesBadMessage(t *testing.T) {
	d, makeItem := newBatchTest(t)
	requireDelivery(t, d.Exec("CREATE TRIGGER fail BEFORE INSERT ON t_message WHEN NEW.client_msg_id='bad' BEGIN SELECT RAISE(ABORT,'reject'); END").Error)
	first, bad, last := makeItem("a", "a1"), makeItem("b", "bad"), makeItem("c", "c1")
	writeDeliveries([]*delivery{first, bad, last})
	requireDelivery(t, first.err)
	requireDelivery(t, last.err)
	if bad.err == nil || bad.result != nil || bad.message.ID != "" || last.result.ID <= first.result.ID {
		t.Fatal("batch failure leaked an aborted ID or lost ordering")
	}
	var n int64
	requireDelivery(t, d.Model(&model.Message{}).Count(&n).Error)
	if n != 2 {
		t.Fatalf("want 2 rows, got %d", n)
	}
	checkChat(t, "a", "g", 1, last.result.ID)
	checkChat(t, "b", "g", 2, last.result.ID)
	checkChat(t, "c", "g", 1, last.result.ID)
}

func TestGroupBatchPreservesLegacyAndSnapshotSemantics(t *testing.T) {
	d, makeItem := newBatchTest(t)
	first, second := makeItem("a", ""), makeItem("a", "")
	writeDeliveries([]*delivery{first, second})
	requireDelivery(t, first.err)
	requireDelivery(t, second.err)
	if first.result.ID >= second.result.ID {
		t.Fatal("legacy sends must have distinct IDs")
	}
	latest := dao.MessageDao.GetLatestMessagesBySessionID(d, "group_g", 2)
	page, _, err := dao.MessageDao.PageMessagesBySessionID(d, "group_g", 1, 1)
	requireDelivery(t, err)
	if len(latest) != 2 || len(page) != 1 || latest[0].ID != second.result.ID || page[0].ID != second.result.ID {
		t.Fatal("batch with shared timestamp sorted incorrectly")
	}
	checkChat(t, "b", "g", 2, second.result.ID)
	active, changed := makeItem("a", "active"), makeItem("a", "changed")
	for i, r := range active.recipients {
		if r.UserID == "b" {
			active.recipients[i].Active = true
		}
	}
	if canBatch([]*delivery{active, changed}) {
		t.Fatal("auto-read snapshot cannot be aggregated")
	}
	// 第二条的收件人快照中 c 已经退出。
	changed.recipients = slices.DeleteFunc(changed.recipients, func(r dao.ChatRecipient) bool { return r.UserID == "c" })
	if canBatch([]*delivery{first, changed}) {
		t.Fatal("membership changes cannot be aggregated")
	}
	writeDeliveries([]*delivery{active, changed})
	requireDelivery(t, active.err)
	requireDelivery(t, changed.err)
	checkChat(t, "a", "g", 0, changed.result.ID)
	checkChat(t, "b", "g", 1, changed.result.ID)
	checkChat(t, "c", "g", 3, active.result.ID)
}

func TestGroupBatchDeadlockRetryIsBounded(t *testing.T) {
	d, makeItem := newBatchTest(t)
	attempts := 0
	requireDelivery(t, d.Callback().Create().After("gorm:create").Register("test:batch_deadlock", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_message" {
			attempts++
			tx.AddError(&mysql.MySQLError{Number: 1213})
		}
	}))
	a, b := makeItem("a", "a1"), makeItem("b", "b1")
	writeDeliveries([]*delivery{a, b})
	if attempts != 3 || a.err == nil || b.err == nil || a.message.ID != "" || b.message.ID != "" {
		t.Fatalf("unexpected batch retry result after %d attempts", attempts)
	}
	var n int64
	requireDelivery(t, d.Model(&model.Message{}).Count(&n).Error)
	if n != 0 {
		t.Fatalf("deadlocked batch wrote %d rows", n)
	}
}

func TestGroupBatchKeepsSenderCountsAndRetryIdentity(t *testing.T) {
	d, makeItem := newBatchTest(t)
	var creates, locks int
	requireDelivery(t, d.Callback().Create().After("gorm:create").Register("test:batch", func(tx *gorm.DB) {
		switch tx.Statement.Table {
		case "t_message":
			creates++
		case "t_message_session_lock":
			locks++
		}
	}))
	first := makeItem("a", "one")
	second := makeItem("b", "one")
	retry := makeItem("a", "one")
	writeDeliveries([]*delivery{first, second, retry})
	for _, item := range []*delivery{first, second, retry} {
		requireDelivery(t, item.err)
	}
	if creates != 1 || locks != 1 {
		t.Errorf("got %d inserts and %d locks", creates, locks)
	}
	if retry.result.ID != first.result.ID || first.result.ID >= second.result.ID {
		t.Fatal("incorrect duplicate ID or message order")
	}
	next := makeItem("a", "two")
	old := makeItem("b", "one")
	writeDeliveries([]*delivery{old, next})
	requireDelivery(t, next.err)
	requireDelivery(t, old.err)
	if old.result.ID != second.result.ID || next.result.ID <= second.result.ID {
		t.Fatal("unexpected ID after retry")
	}
	checkChat(t, "a", "g", 1, next.result.ID)
	checkChat(t, "b", "g", 2, next.result.ID)
	checkChat(t, "c", "g", 3, next.result.ID)
}
