package push

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAlert(t *testing.T) {
	e := &event.WsDataEvent{Data: &event.WsData{Type: "message", Content: map[string]string{"sceneType": "group", "toId": "group-id", "fromId": "sender", "text": "private"}}}
	a, ok := decode(e)
	if !ok || a.peer != "group-id" {
		t.Fatal(a)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "linyu_message.wav") {
			t.Error("missing message sound")
		}
		if strings.Contains(string(b), "private") || !strings.Contains(string(b), "group-id") || r.Header.Get("apns-push-type") != "alert" || !strings.HasPrefix(r.Header.Get("Authorization"), "bearer ") {
			t.Error("invalid alert")
		}
		if r.URL.Path == "/3/device/expired" {
			w.WriteHeader(410)
		}
	}))
	defer server.Close()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{endpoint: server.URL, client: server.Client(), key: key, kid: "test", team: "test", topic: "chat.linyu.mobile"}
	for _, token := range []string{"valid", "expired"} {
		invalid, err := p.send(token, a)
		if err != nil || invalid != (token == "expired") {
			t.Fatal(invalid, err)
		}
	}
	e.Data.Type = "call"
	e.Data.Content = map[string]string{"action": "invite", "fromId": "sender"}
	if invite, ok := decode(e); !ok || invite.sound != "linyu_call.wav" {
		t.Error("missing incoming call ringtone")
	}
	e.Data.Content = map[string]string{"action": "invite", "fromId": "sender", "callType": "video"}
	if invite, ok := decode(e); !ok || invite.sound != "linyu_video.wav" {
		t.Error("missing video invitation ringtone")
	}
	e.Data.Content = map[string]string{"action": "hangup", "fromId": "sender"}
	if _, ok = decode(e); ok {
		t.Error("hangup must not ring")
	}
}
