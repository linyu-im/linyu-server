package dao

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"gorm.io/gorm"
)

func TestIncrementalHistoryPages(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Message{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"103", "101", "102", "104"} {
		session := "one"
		if id == "102" {
			session = "two"
		}
		if err := db.Create(&model.Message{ID: id, SessionID: session, SceneType: "user"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		after string
		size  int
		want  string
	}{
		{"", 2, "101103"}, {"103", 2, "104"}, {"104", 2, ""}, {"", 0, "101103104"},
	} {
		rows, err := MessageDao.ListMessagesBySessionIDSinceMsgID(db, "one", c.after, c.size)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, m := range rows {
			got += m.ID
		}
		if got != c.want {
			t.Fatalf("after=%q limit=%d: got %s, want %s", c.after, c.size, got, c.want)
		}
	}
}
