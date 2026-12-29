package ws

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHistoryReplyIsBoundToOneSocket(t *testing.T) {
	m := testManager(t)
	active := testClient("u")
	active.instance = "window"
	active.attempt = 9
	other := testClient("u")
	other.Device = "mobile"
	other.instance = "other"
	other.attempt = 9
	m.Users["u"] = map[string]*Client{"desktop": active, "mobile": other}
	rows := []string{"row"}
	for _, key := range []string{"window:8:n", "window:10:n", "old:9:n", "window:9:", "window:9:n:n", "bad"} {
		m.TryHistoryReply("u", key, rows)
	}
	m.TryHistoryReply("wrong", "window:9:n", rows)
	m.TryHistoryReply("u", "window:9:n", []string{strings.Repeat("x", 300000)})
	if len(active.send) != 0 || len(other.send) != 0 {
		t.Fatal("mismatched or oversized history sent")
	}
	m.TryHistoryReply("u", "window:9:n", rows)
	if len(active.send) != 1 || len(other.send) != 0 {
		t.Fatal("wrong receiver")
	}
	var response Response
	if json.Unmarshal(<-active.send, &response) != nil || response.SeqId != "window:9:n" || response.Route != "history-reply" || response.Code != 200 {
		t.Fatalf("bad response: %+v", response)
	}
	for len(active.send) < cap(active.send) {
		active.send <- []byte("busy")
	}
	m.TryHistoryReply("u", "window:9:n", rows)
}
