package ws

import (
	"fmt"
	"testing"
	"time"

	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
)

func TestStaleConnectionCannotReplaceNewerAttempt(t *testing.T) {
	m := testManager(t)
	current := testClient("a")
	current.instance, current.attempt = "home", 2
	m.Join("a", current)
	key := fmt.Sprintf(constant.RedisKey.UserActiveSession, "a", "desktop")
	if err := db.CacheDB.SetObject(key, []string{"user_a_b"}, 0); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []uint64{1, 2} {
		delayed := testClient("a")
		delayed.instance, delayed.attempt = "home", attempt
		m.Join("a", delayed)
		select {
		case <-delayed.done:
		default:
			t.Error("stale socket still open")
		}
		m.Leave(delayed)
		if m.clientForDevice("a", "desktop") != current {
			t.Fatal("late handshake replaced the healthy connection")
		}
	}
	var sessions []string
	if err := db.CacheDB.GetObject(key, &sessions); err != nil || len(sessions) != 1 {
		t.Fatalf("late attempt cleared active cache: %v %+v", err, sessions)
	}
	restarted := testClient("a")
	restarted.instance, restarted.attempt = "new-process", 1
	m.Join("a", restarted)
	if m.clientForDevice("a", "desktop") != restarted {
		t.Error("new process could not replace old one")
	}
}

func TestActiveSessionsBelongToCurrentConnection(t *testing.T) {
	m := testManager(t)
	key := func(device string) string { return fmt.Sprintf(constant.RedisKey.UserActiveSession, "a", device) }
	set := func(device string) {
		t.Helper()
		if err := db.CacheDB.SetObject(key(device), []string{"user_a_b"}, 0); err != nil {
			t.Fatal(err)
		}
	}
	check := func(device string, want bool) {
		t.Helper()
		got, err := db.CacheDB.Exists(key(device))
		if err != nil || got != want {
			t.Errorf("active cache %s = %v, want %v: %v", device, got, want, err)
		}
	}
	desktop := testClient("a")
	mobile := testClient("a")
	mobile.Device = "mobile"
	m.Join("a", mobile)
	set("mobile")
	set("desktop") // 上次进程退出时遗留的状态。
	m.Join("a", desktop)
	check("desktop", false)
	set("desktop")
	m.Join("a", desktop)
	check("desktop", true)
	next := testClient("a")
	m.Join("a", next)
	check("desktop", false)
	set("desktop")
	m.Leave(desktop)
	check("desktop", true)
	m.Leave(next)
	check("desktop", false)
	check("mobile", true)
	m.Leave(mobile)
	check("mobile", false)
}

func TestRetryExhaustionOnlyRetiresPersistentlyBlockedConnection(t *testing.T) {
	previous := RetryIntervals
	RetryIntervals = []time.Duration{60 * time.Millisecond}
	defer func() { RetryIntervals = previous }()
	m := testManager(t)
	blocked := func(id string) *Client {
		c := testClient(id)
		for len(c.send) < cap(c.send) {
			c.send <- []byte("queued")
		}
		m.Join(id, c)
		return c
	}
	slow := blocked("slow")
	recovered := blocked("recovered")
	blocked("replaced")
	acked := blocked("acked")
	pending := testClient("pending")
	m.Join("pending", pending)
	m.SendToUsers("notice", []string{"slow", "recovered", "replaced", "acked", "pending"}, "hello")
	next := blocked("replaced")
	<-recovered.send // 末次重试有一个空位，但暂不 ACK。
	AckHandler(acked, &Request{SeqId: "notice"})
	for len(pending.send) < cap(pending.send) {
		pending.send <- []byte("queued")
	}
	wait := time.Now().Add(2 * time.Second)
	for {
		found := false
		m.RetryMessages.Range(func(_, _ any) bool { found = true; return false })
		if !found {
			break
		}
		if time.Now().After(wait) {
			t.Fatal("retry timers did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-slow.done:
	case <-time.After(250 * time.Millisecond):
		t.Error("a permanently full queue silently lost a message without reconnecting")
	}
	for _, c := range []*Client{recovered, next, acked, pending} {
		select {
		case <-c.done:
			t.Errorf("%s must not be disconnected", c.UserId)
		default:
		}
	}
	if len(recovered.send) != cap(recovered.send) {
		t.Error("last retry was not enqueued")
	}
	// 等待可能正在执行的退出完成，避免共享的测试缓存先被清理。
	for _, c := range []*Client{slow, recovered, next, acked, pending} {
		m.Leave(c)
	}
}
