package service

import (
	"errors"
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 双方都可能发起或处理申请。固定顺序锁定用户，避免首次申请尚无记录可锁时重复建单。
// 清理旧关系时允许对方账号已注销。
func friendWrite(a, b string, requireBoth bool, fn func(*gorm.DB) error) error {
	if a == b || a == "" || b == "" {
		return errors.New("param.error")
	}
	return chatWrite(func(tx *gorm.DB) error {
		var ids []string
		err := tx.Model(&basicModel.User{}).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id IN ?", []string{a, b}).Order("id").Pluck("id", &ids).Error
		if err != nil {
			return err
		}
		if requireBoth && len(ids) != 2 {
			return errors.New("common.data-not-exist")
		}
		return fn(tx)
	})
}

func pendingFriends(tx *gorm.DB, a, b string, both bool) *gorm.DB {
	q := tx.Model(&basicModel.Apply{}).Where("type = ? AND status = ?", constant.ApplyType.Friend, constant.ApplyStatus.Wait)
	if both {
		return q.Where("((user_id = ? AND peer_id = ?) OR (user_id = ? AND peer_id = ?))", a, b, b, a)
	}
	return q.Where("user_id = ? AND peer_id = ?", a, b)
}

func notifyFriendChange(actor string, users ...string) {
	_ = eventbus.GlobalBus.Publish(event.WsDataEvent{
		FromUserId: actor, ToUserIds: users,
		Data: &event.WsData{SeqId: utils.GenerateSfIDString(), Type: constant.WsDataType.Notify,
			Content: map[string]string{"action": "friend_requests_changed"}},
	})
}

func closeFriendRequest(actor string, apply *basicModel.Apply, status string) error {
	err := friendWrite(apply.UserID, apply.PeerID, false, func(tx *gorm.DB) error {
		if err := resolvePending(tx, apply, status); err != nil {
			return err
		}
		return pendingFriends(tx, apply.UserID, apply.PeerID, false).Update("status", status).Error
	})
	if err == nil {
		notifyFriendChange(actor, apply.UserID, apply.PeerID)
	}
	return err
}
