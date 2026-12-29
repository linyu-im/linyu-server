package ws

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RussellLuo/timingwheel"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db/cache"
)

func testManager(t *testing.T) *ClientManager {
	previous, cacheDB := Manager, db.CacheDB
	tw := timingwheel.NewTimingWheel(time.Millisecond, 100)
	tw.Start()
	m := &ClientManager{Tw: tw, Users: make(map[string]map[string]*Client)}
	Manager, db.CacheDB = m, cache.NewOtterClient()
	t.Cleanup(func() {
		tw.Stop()
		Manager, db.CacheDB = previous, cacheDB
	})
	return m
}

func testClient(userID string) *Client {
	return &Client{UserId: userID, Device: "desktop", HeartbeatTime: uint64(time.Now().Unix()), send: make(chan []byte, 4), done: make(chan struct{})}
}

func TestLateWriterExitKeepsNewConnectionOnline(t *testing.T) {
	m := testManager(t)
	old, next := testClient("a"), testClient("a")
	m.Join("a", old)
	m.Join("a", next)
	old.stop()
	old.Write()
	m.SendToUser("101", "a", "hello")
	if len(next.send) != 1 {
		t.Error("replacement connection did not receive the message")
	}
	devices, err := db.CacheDB.SMembers(m.onlineDevicesKey("a"))
	if err != nil || len(devices) != 1 || devices[0] != "desktop" {
		t.Errorf("unexpected online devices %v: %v", devices, err)
	}
}

func TestAckOnlyStopsOwnRetry(t *testing.T) {
	m := testManager(t)
	a, b := testClient("a"), testClient("b")
	m.Join("a", a)
	m.Join("b", b)
	m.SendToUsers("102", []string{"a", "b"}, "hello")
	if len(a.send) != 1 || len(b.send) != 1 {
		t.Fatal("both users should receive the first delivery")
	}
	AckHandler(a, &Request{Device: "desktop", SeqId: "102"})
	var pending []string
	m.RetryMessages.Range(func(_, v any) bool { pending = append(pending, v.(*RetryMessage).UserId); return true })
	if len(pending) != 1 || pending[0] != "b" {
		t.Fatalf("pending users = %v, want [b]", pending)
	}
}

func TestFullQueueDoesNotBlockFanout(t *testing.T) {
	m := testManager(t)
	a, b := testClient("a"), testClient("b")
	for len(a.send) < cap(a.send) {
		a.send <- []byte("busy")
	}
	m.Join("a", a)
	m.Join("b", b)
	sent := make(chan struct{})
	go func() { m.SendToUsers("103", []string{"a", "b"}, "hello"); close(sent) }()
	select {
	case <-sent:
		if len(b.send) != 1 {
			t.Error("second user missed delivery")
		}
	case <-time.After(time.Second):
		<-a.send
		<-sent
		t.Fatal("a full queue blocked the next recipient")
	}
}

func TestConcurrentReconnectHeartbeatAndFanout(t *testing.T) {
	m := testManager(t)
	online := testClient("a")
	online.send = make(chan []byte, 250)
	m.Join("a", online)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			desktop := testClient("a")
			desktop.Device = "other"
			m.Join("a", desktop)
			m.Leave(desktop)
		}
	})
	wg.Go(func() {
		for range 100 {
			ProcessData(online, &Request{Device: "desktop", Route: "heartbeat"})
		}
	})
	wg.Go(func() {
		for i := range 100 {
			m.CleanExpiredClients()
			m.SendToUser(fmt.Sprint(i), "a", "hello")
		}
	})
	wg.Wait()
	if len(online.send) != 200 {
		t.Errorf("received %d of 200 frames", len(online.send))
	}
}

func TestExpiryRechecksCurrentHeartbeat(t *testing.T) {
	m := testManager(t)
	c := testClient("a")
	c.HeartbeatTime = 1
	m.Join("a", c)
	cutoff := uint64(time.Now().Add(-10 * time.Minute).Unix())
	ProcessData(c, &Request{Device: "desktop", Route: "heartbeat"})
	m.leave(c, cutoff)
	m.SendToUser("201", "a", "hello")
	if len(c.send) != 2 {
		t.Error("fresh heartbeat did not cancel expiry")
	}
}

type countedPayload struct{ marshals int }

func (p *countedPayload) MarshalJSON() ([]byte, error) {
	p.marshals++
	return []byte(`{"text":"hello"}`), nil
}

func TestGroupFanoutEncodesEachDeviceFrameOnce(t *testing.T) {
	m := testManager(t)
	var users []string
	var clients []*Client
	for i := range 20 {
		c := testClient(fmt.Sprint(i))
		if i%2 == 0 {
			c.Device = "mobile"
		}
		users = append(users, c.UserId)
		clients = append(clients, c)
		m.Join(c.UserId, c)
	}
	payload := &countedPayload{}
	m.SendToUsers("202", users, payload)
	for _, c := range clients {
		if len(c.send) != 1 {
			t.Fatalf("missing delivery for %s", c.UserId)
		}
		var frame Response
		if err := json.Unmarshal(<-c.send, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Device != c.Device || frame.SeqId != "202" || frame.Data.(map[string]any)["text"] != "hello" {
			t.Errorf("unexpected frame %#v", frame)
		}
	}
	if payload.marshals > 2 {
		t.Errorf("encoded %d times for two device types", payload.marshals)
	}
}
