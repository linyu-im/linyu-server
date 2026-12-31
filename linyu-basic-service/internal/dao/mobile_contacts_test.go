package dao

import (
	"github.com/glebarez/sqlite"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"gorm.io/gorm"
	"testing"
)

func TestGroupContactIsNotAFriendSession(t *testing.T) {
	d, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.AutoMigrate(&model.Contacts{}); err != nil {
		t.Fatal(err)
	}
	if err = d.Create(&model.Contacts{ID: "one", UserID: "me", PeerId: "group", PeerType: constant.ContactsPeerType.Group}).Error; err != nil {
		t.Fatal(err)
	}
	if ContactsDao.IsFriendBothOr(d, "me", "group") {
		t.Fatal("group history will resolve to a private session")
	}
	if err = d.Create(&model.Contacts{ID: "two", UserID: "friend", PeerId: "me", PeerType: constant.ContactsPeerType.Friend}).Error; err != nil {
		t.Fatal(err)
	}
	if !ContactsDao.IsFriendBothOr(d, "me", "friend") {
		t.Fatal("missing reverse relationship")
	}
}
