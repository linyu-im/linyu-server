package service

import (
	"slices"
	"testing"

	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
)

func TestReadNotifiesOtherDevicesOnlyWhenUnreadChanges(t *testing.T) {
	d := deliveryDB(t)
	for _, id := range []string{"99", "100", "101"} {
		requireDelivery(t, d.Create(deliveryMessage(id)).Error)
	}
	probe := &deliveryProbe{}
	eventbus.GlobalBus = probe
	for i, through := range []string{"99", "99", "98", "101", "101", ""} {
		requireDelivery(t, ChatService.MarkRead("b", &param.ChatMarkReadParam{ChatId: "2", LastReadId: through}))
		want := []int{1, 1, 1, 2, 2, 2}[i]
		if len(probe.sent) != want {
			t.Fatalf("after %q: expected %d events, got %d", through, want, len(probe.sent))
		}
	}
	for _, e := range probe.sent {
		data := e.Data.Content.(map[string]string)
		if e.Data.Type != "notify" || data["action"] != "chat_changed" || data["kind"] != "read" || data["chatId"] != "2" || !slices.Equal(e.ToUserIds, []string{"b"}) {
			t.Fatalf("unexpected read event: %+v", e)
		}
	}
	requireDelivery(t, ChatService.ChatDelete("b", &param.ChatDeleteParam{ChatId: "2"}))
	requireDelivery(t, ChatService.ChatDelete("b", &param.ChatDeleteParam{ChatId: "2"}))
	if len(probe.sent) != 3 || probe.sent[2].Data.Content.(map[string]string)["kind"] != "delete" {
		t.Fatal("expected exactly one committed delete event")
	}
	requireDelivery(t, d.AutoMigrate(&model.Group{}, &model.Contacts{}, &model.User{}))
	list, err := ChatService.ChatList("b")
	requireDelivery(t, err)
	if list == nil || len(list) != 0 {
		t.Fatal("removing the last chat must return an empty list, not null")
	}
}
