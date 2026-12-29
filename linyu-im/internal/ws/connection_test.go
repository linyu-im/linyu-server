package ws

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Drive the actual socket pumps and request handler, including delayed disconnect of a replaced client.
func TestSocketReconnectAndIndependentAck(t *testing.T) {
	manager := testManager(t)
	var upgrader websocket.Upgrader
	ready := make(chan struct{})
	finished := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		client := NewClient(conn, strings.TrimPrefix(r.URL.Path, "/"), "desktop")
		manager.Join(client.UserId, client)
		ready <- struct{}{}
		readDone := make(chan struct{})
		go func() { client.Read(); close(readDone) }()
		client.Write()
		<-readDone
		finished <- client.UserId
	}))
	defer server.Close()
	dial := func(id string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/"+id, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Fatal("client not registered")
		}
		return conn
	}
	waitExit := func() {
		t.Helper()
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
			t.Fatal("client pumps did not stop")
		}
	}
	old := dial("a")
	a := dial("a")
	if _, _, err := old.ReadMessage(); err == nil {
		t.Fatal("old socket still receiving messages")
	}
	waitExit()
	b := dial("b")
	manager.SendToUsers("901", []string{"a", "b"}, "payload")
	for _, conn := range []*websocket.Conn{a, b} {
		var frame Response
		if err := conn.ReadJSON(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Route != "server" || frame.SeqId != "901" || frame.Data != "payload" {
			t.Fatalf("invalid push: %+v", frame)
		}
	}
	if err := a.WriteJSON(Request{SeqId: "901", Device: "desktop", Route: "ack"}); err != nil {
		t.Fatal(err)
	}
	var ack Response
	if err := a.ReadJSON(&ack); err != nil {
		t.Fatal(err)
	}
	if ack.Route != "ack" || ack.Code != 200 {
		t.Fatalf("invalid ACK: %+v", ack)
	}
	for _, id := range []string{"a", "b"} {
		_, pending := manager.RetryMessages.Load(retryKey{UserId: id, Device: "desktop", SeqId: "901"})
		if pending != (id == "b") {
			t.Errorf("unexpected retry status for %s", id)
		}
	}
	_ = a.Close()
	_ = b.Close()
	waitExit()
	waitExit()
}
