package service

import (
	"errors"

	basicDao "github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	basicParam "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ApplyService = newApplyService()

func newApplyService() *applyService {
	return &applyService{}
}

type applyService struct{}

func (s applyService) ApplyAddFriend(userId string, param *basicParam.ApplyAddFriendParam) error {
	if !constant.ApplySource.Validate(param.ApplySource) {
		return errors.New("param.error")
	}
	apply := &basicModel.Apply{
		ID:          utils.GenerateSfIDString(),
		UserID:      userId,
		PeerID:      param.PeerId,
		Describe:    param.Describe,
		ApplySource: param.ApplySource,
		Type:        constant.ApplyType.Friend,
		Status:      constant.ApplyStatus.Wait,
	}
	var created bool
	err := friendWrite(userId, param.PeerId, true, func(tx *gorm.DB) error {
		created = false
		if basicDao.ContactsDao.IsFriendBothAnd(tx, userId, param.PeerId) {
			return errors.New("basic.contacts.friend-already-exists")
		}
		var count int64
		if err := pendingFriends(tx, userId, param.PeerId, false).Count(&count).Error; err != nil || count > 0 {
			return err
		}
		created = true
		return basicDao.ApplyDao.Create(tx, apply)
	})
	if err != nil || !created {
		return err
	}
	//发送申请消息
	_ = eventbus.GlobalBus.Publish(event.WsDataEvent{
		FromUserId: userId,
		ToUserIds:  []string{param.PeerId},
		Data: &event.WsData{
			SeqId:   apply.ID,
			Type:    constant.WsDataType.Apply,
			Content: apply,
		},
	})
	return nil
}

func (s applyService) ApplyAddGroup(userId string, param *basicParam.ApplyAddGroupParam) error {
	if !constant.ApplySource.Validate(param.ApplySource) {
		return errors.New("param.error")
	}
	apply := &basicModel.Apply{
		ID:          utils.GenerateSfIDString(),
		UserID:      userId,
		PeerID:      param.GroupId,
		Describe:    param.Describe,
		ApplySource: param.ApplySource,
		Type:        constant.ApplyType.Group,
		Status:      constant.ApplyStatus.Wait,
	}
	var created bool
	err := changeGroup(param.GroupId, func(tx *gorm.DB, group *basicModel.Group) error {
		if basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, userId) != nil {
			return errors.New("basic.group.member-already-exists")
		}
		var count int64
		if err := pendingGroupRequests(tx, group.ID).Where("user_id = ?", userId).Count(&count).Error; err != nil || count > 0 {
			return err
		}
		created = true
		return basicDao.ApplyDao.Create(tx, apply)
	})
	if err != nil || !created {
		return err
	}
	// 通知群管理员
	adminIds := basicDao.GroupMemberDao.GetAdminUserIdsByGroupId(db.RDB, param.GroupId)
	if len(adminIds) > 0 {
		_ = eventbus.GlobalBus.Publish(event.WsDataEvent{
			FromUserId: userId,
			ToUserIds:  adminIds,
			Data: &event.WsData{
				SeqId:   apply.ID,
				Type:    constant.WsDataType.Apply,
				Content: apply,
			},
		})
	}
	return nil
}

func (s applyService) ApplyAgreeFriend(userId string, param *basicParam.ApplyAgreeFriendParam) error {
	apply := basicDao.ApplyDao.GetById(db.RDB, param.ApplyId)
	if apply == nil {
		return errors.New("common.data-not-exist")
	}
	if apply.PeerID != userId || apply.Type != constant.ApplyType.Friend {
		return errors.New("param.error")
	}
	err := friendWrite(userId, apply.UserID, true, func(tx *gorm.DB) error {
		// 更新申请信息
		if err := resolvePending(tx, apply, constant.ApplyStatus.Agree); err != nil {
			return err
		}
		// 新增通讯双方关系
		if err := createContactIfNotExist(tx, userId, apply.UserID); err != nil {
			return err
		}
		if err := createContactIfNotExist(tx, apply.UserID, userId); err != nil {
			return err
		}
		// 同意后同步结束反向申请及老版本产生的重复申请。
		return pendingFriends(tx, userId, apply.UserID, true).Update("status", constant.ApplyStatus.Agree).Error
	})
	if err == nil {
		notifyFriendChange(userId, userId, apply.UserID)
	}
	return err
}

func pendingGroupRequests(tx *gorm.DB, groupID string) *gorm.DB {
	return tx.Model(&basicModel.Apply{}).Where("peer_id = ? AND type = ? AND status = ?", groupID, constant.ApplyType.Group, constant.ApplyStatus.Wait)
}

// DecideGroup checks the current role and consumes the request in the same
// transaction as membership, address book and member count updates.
func (s applyService) DecideGroup(userID, id string, agree bool) error {
	// 先确定群，再统一按群、申请的顺序加锁并重新验证待办状态。
	pending := basicDao.ApplyDao.GetById(db.RDB, id)
	if pending == nil || pending.Type != constant.ApplyType.Group {
		return errors.New("common.data-not-exist")
	}
	var joined string
	err := changeGroup(pending.PeerID, func(tx *gorm.DB, group *basicModel.Group) error {
		var request basicModel.Apply
		lock := clause.Locking{Strength: "UPDATE"}
		if pendingGroupRequests(tx, group.ID).Clauses(lock).Where("id = ?", id).First(&request).Error != nil {
			return errors.New("common.data-not-exist")
		}
		var admin basicModel.GroupMember
		if tx.Clauses(lock).Where("group_id = ? AND user_id = ? AND member_role = ?", request.PeerID, userID, constant.MemberRole.Admin).First(&admin).Error != nil {
			return errors.New("param.error")
		}
		status := constant.ApplyStatus.Reject
		if agree {
			status = constant.ApplyStatus.Agree
			if basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, request.UserID) == nil {
				member := &basicModel.GroupMember{ID: utils.GenerateSfIDString(), GroupID: group.ID, UserID: request.UserID, MemberRole: constant.MemberRole.Member}
				if err := basicDao.GroupMemberDao.Create(tx, member); err != nil {
					return err
				}
				joined = request.UserID
			}
			if err := createGroupContactIfNotExist(tx, request.UserID, group.ID); err != nil {
				return err
			}
			if err := basicDao.GroupDao.UpdateMemberNum(tx, group.ID); err != nil {
				return err
			}
		}
		if err := resolvePending(tx, &request, status); err != nil {
			return err
		}
		return pendingGroupRequests(tx, group.ID).Where("user_id = ?", request.UserID).Update("status", constant.ApplyStatus.Cancel).Error
	})
	if err == nil && joined != "" {
		notifyGroupChange(userID, pending.PeerID, "group_joined", []string{joined})
		notifyGroupRoster(userID, pending.PeerID, joined)
	} else if err == nil {
		notifyGroupRequestChange(userID, pending)
	}
	return err
}

func notifyGroupRequestChange(actor string, apply *basicModel.Apply) {
	admins := basicDao.GroupMemberDao.GetAdminUserIdsByGroupId(db.RDB, apply.PeerID)
	targets := append([]string{apply.UserID}, uniqueInvitees(apply.UserID, admins)...)
	notifyGroupChange(actor, apply.PeerID, "group_requests_changed", targets)
}

func resolvePending(tx *gorm.DB, request *basicModel.Apply, status string) error {
	result := tx.Model(request).Where("status = ?", constant.ApplyStatus.Wait).Update("status", status)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("param.error")
	}
	return nil
}

func (s applyService) ApplyReject(userId string, param *basicParam.ApplyRejectParam) error {
	apply := basicDao.ApplyDao.GetById(db.RDB, param.ApplyId)
	if apply != nil && apply.Type == constant.ApplyType.Group {
		return s.DecideGroup(userId, param.ApplyId, false)
	}
	if apply == nil {
		return errors.New("common.data-not-exist")
	}
	if apply.PeerID != userId || apply.Status != constant.ApplyStatus.Wait {
		return errors.New("param.error")
	}
	return closeFriendRequest(userId, apply, constant.ApplyStatus.Reject)
}

func (s applyService) ApplyCancel(userId string, param *basicParam.ApplyCancelParam) error {
	apply := basicDao.ApplyDao.GetById(db.RDB, param.ApplyId)
	if apply == nil {
		return errors.New("common.data-not-exist")
	}
	if apply.UserID != userId || apply.Status != constant.ApplyStatus.Wait {
		return errors.New("param.error")
	}
	if apply.Type == constant.ApplyType.Friend {
		return closeFriendRequest(userId, apply, constant.ApplyStatus.Cancel)
	}
	err := resolvePending(db.RDB, apply, constant.ApplyStatus.Cancel)
	if err == nil && apply.Type == constant.ApplyType.Group {
		notifyGroupRequestChange(userId, apply)
	}
	return err
}

func (s applyService) ApplyFriendList(userId string) ([]*basicModel.Apply, error) {
	return s.FriendRequests(userId, true)
}

func (s applyService) FriendRequests(userId string, markRead bool) ([]*basicModel.Apply, error) {
	list, err := basicDao.ApplyDao.ApplyFriendList(db.RDB, userId)
	if err != nil || !markRead {
		return list, err
	}
	lastReadId := "0"
	if len(list) > 0 {
		lastReadId = list[0].ID
	}
	_ = basicDao.UserBadgeDao.UpsertLastReadID(db.RDB, userId, constant.BadgeCode.NewFriend, lastReadId)
	return list, nil
}

func (s applyService) ApplyGroupList(userId string) ([]*basicModel.Apply, error) {
	return s.GroupRequests(userId, true)
}

func (s applyService) GroupRequests(userId string, markRead bool) ([]*basicModel.Apply, error) {
	list, err := basicDao.ApplyDao.ApplyGroupList(db.RDB, userId)
	if err != nil || !markRead {
		return list, err
	}
	var last string
	for _, request := range list {
		if request.UserID != userId && request.Status == constant.ApplyStatus.Wait {
			last = newerBadgeID(last, request.ID)
		}
	}
	return list, markGroupBadgeRead(userId, groupApplyBadge, last)
}

func createContactIfNotExist(tx *gorm.DB, userID, peerID string) error {
	if !basicDao.ContactsDao.IsFriend(tx, userID, peerID) {
		return basicDao.ContactsDao.Create(tx, &basicModel.Contacts{
			ID:       utils.GenerateSfIDString(),
			UserID:   userID,
			PeerId:   peerID,
			PeerType: constant.ContactsPeerType.Friend,
		})
	}
	return nil
}
