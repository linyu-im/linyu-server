package push

import (
	"testing"

	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
)

func TestApplicationNotificationRoute(t *testing.T) {
	for kind, peer := range map[string]string{"group": "notices", "friend": "requests"} {
		e := &event.WsDataEvent{Data: &event.WsData{Type: "apply", Content: map[string]string{"type": kind, "userId": "applicant", "peerId": "target"}}}
		if a, ok := decode(e); !ok || a.peer != peer {
			t.Fatalf("%s should open %s, got %+v", kind, peer, a)
		}
	}
	e := &event.WsDataEvent{Data: &event.WsData{Type: "notify", Content: map[string]string{"action": "friend_requests_changed"}}}
	if _, ok := decode(e); ok {
		t.Fatal("silent roster changes must not trigger a notification")
	}
}
