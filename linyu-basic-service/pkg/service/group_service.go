package service

import (
	"encoding/json"
	"errors"
	"strings"

	basicDao "github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	basicParam "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/result"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/request"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/response"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var GroupService = newGroupService()

func newGroupService() *groupService {
	return &groupService{}
}

type groupService struct{}

// 成员变更必须等同一进程中使用旧成员快照的消息完成提交，避免移除后写回会话。
// 群行锁与入群审批保持一致，避免并发邀请重复加入。
func changeGroup(groupID string, apply func(*gorm.DB, *basicModel.Group) error) error {
	sessionID := utils.GenerateGroupSessionID(groupID)
	q := acquireWriter(sessionID)
	defer q.release(sessionID)
	q.membership.Lock()
	defer q.membership.Unlock()
	return db.RDB.Transaction(func(tx *gorm.DB) error {
		var group basicModel.Group
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", groupID).First(&group).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.New("param.error")
			}
			return err
		}
		return apply(tx, &group)
	})
}

// 仅在事务提交后通知相关用户刷新通讯录，不生成聊天消息或入群申请。
func notifyGroupChange(actor, groupID, action string, targets []string) {
	if len(targets) == 0 {
		return
	}
	_ = eventbus.GlobalBus.Publish(event.WsDataEvent{
		FromUserId: actor,
		ToUserIds:  targets,
		Data: &event.WsData{
			SeqId:   utils.GenerateSfIDString(),
			Type:    constant.WsDataType.Notify,
			Content: map[string]string{"action": action, "groupId": groupID},
		},
	})
}

// 已加入或离开的用户有单独的通知。其他成员（含操作者的其他端）也需要刷新。
func notifyGroupRoster(actor, groupID string, alreadyNotified ...string) {
	skip := make(map[string]bool, len(alreadyNotified))
	for _, id := range alreadyNotified {
		skip[id] = true
	}
	var remaining []string
	for _, id := range GroupService.GetMemberUserIdsByGroupId(groupID) {
		if !skip[id] {
			remaining = append(remaining, id)
		}
	}
	notifyGroupChange(actor, groupID, "group_members_changed", remaining)
}

func uniqueInvitees(inviter string, ids []string) []string {
	seen := map[string]bool{inviter: true, "": true}
	var result []string
	for _, id := range ids {
		if !seen[id] {
			result = append(result, id)
			seen[id] = true
		}
	}
	return result
}

func (s groupService) GroupCreate(userId string, param *basicParam.GroupCreateParam) (*basicModel.Group, error) {
	// 邀请的用户必须是好友
	var friendIds = []string{userId}
	for _, friendId := range uniqueInvitees(userId, param.GroupMemberList) {
		if is := basicDao.ContactsDao.IsFriendBothAnd(db.RDB, userId, friendId); is {
			friendIds = append(friendIds, friendId)
		}
	}
	if len(friendIds) == 1 {
		return nil, errors.New("basic.group.no-friend-selected")
	}
	// 查询当前最大群号
	maxNumber, _ := basicDao.GroupDao.GetMaxGroupNumber(db.RDB)
	// 生成纯数字唯一群号
	number := utils.GenerateGroupNumber(maxNumber, func(number string) bool {
		user := basicDao.GroupDao.GetGroupByGroupNumber(db.RDB, number)
		return user == nil
	})
	groupId := utils.GenerateSfIDString()
	group := &basicModel.Group{
		ID:            groupId,
		Name:          buildGroupNameFromFriendIds(friendIds),
		CreatorUserID: userId,
		OwnerUserID:   userId,
		GroupNumber:   number,
		MemberNum:     len(friendIds),
	}
	// 创建群聊
	err := db.RDB.Transaction(func(tx *gorm.DB) error {
		// 群成员关系新建
		for _, id := range friendIds {
			// 判断角色
			memberRole := constant.MemberRole.Member
			if userId == id {
				memberRole = constant.MemberRole.Admin
			}
			member := &basicModel.GroupMember{
				ID:         utils.GenerateSfIDString(),
				GroupID:    group.ID,
				UserID:     id,
				MemberRole: memberRole,
			}
			if err := basicDao.GroupMemberDao.Create(tx, member); err != nil {
				return err
			}
			if err := createGroupContactIfNotExist(tx, id, group.ID); err != nil {
				return err
			}
		}
		// 新建群
		if err := basicDao.GroupDao.Create(tx, group); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	basicDao.GroupDao.UpdateMaxGroupNumberCache(number)
	notifyGroupChange(userId, group.ID, "group_joined", friendIds[1:])
	notifyGroupChange(userId, group.ID, "group_members_changed", []string{userId})
	return group, nil
}

func buildGroupNameFromFriendIds(friendIds []string) string {
	limit := min(3, len(friendIds))
	names := make([]string, 0, limit)
	for _, id := range friendIds[:limit] {
		user := basicDao.UserDao.GetUserById(db.RDB, id)
		if user != nil && user.Username != "" {
			names = append(names, user.Username)
		}
	}
	return strings.Join(names, "、")
}

func createGroupContactIfNotExist(tx *gorm.DB, userID, groupID string) error {
	if basicDao.ContactsDao.IsGroupContact(tx, userID, groupID) {
		return nil
	}
	return basicDao.ContactsDao.Create(tx, &basicModel.Contacts{
		ID:       utils.GenerateSfIDString(),
		UserID:   userID,
		PeerId:   groupID,
		PeerType: constant.ContactsPeerType.Group,
	})
}

func (s groupService) GroupDissolve(userId string, param *basicParam.GroupDissolveParam) error {
	var memberIds []string
	extra, _ := json.Marshal(basicModel.GroupNoticeExtra{
		GroupID: param.GroupId,
		Status:  constant.GroupNoticeStatus.Dissolve,
	})

	err := changeGroup(param.GroupId, func(tx *gorm.DB, group *basicModel.Group) error {
		if group.OwnerUserID != userId {
			return errors.New("param.error")
		}
		var err error
		memberIds, err = basicDao.GroupMemberDao.GetMemberUserIdsByGroupId(tx, param.GroupId)
		if err != nil {
			return err
		}
		// 清空群成员
		if err := basicDao.GroupMemberDao.UnscopedDeleteMemberByGroupId(tx, param.GroupId); err != nil {
			return err
		}
		// 删除群相关通讯录
		if err := basicDao.ContactsDao.UnscopedDeleteByGroupId(tx, param.GroupId); err != nil {
			return err
		}
		// 删除群相关聊天列表
		if err := basicDao.ChatDao.UnscopedDeleteByGroupId(tx, param.GroupId); err != nil {
			return err
		}
		// 删除群聊
		if err := pendingGroupRequests(tx, group.ID).Update("status", constant.ApplyStatus.Cancel).Error; err != nil {
			return err
		}
		if err := basicDao.GroupDao.DeleteById(tx, param.GroupId); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 给每个群成员发送解散通知（失败不影响主流程）
	var notices []*basicModel.Notice
	for _, memberId := range memberIds {
		notices = append(notices, &basicModel.Notice{
			ID:           utils.GenerateSfIDString(),
			UserID:       memberId,
			SenderID:     "system",
			Type:         constant.NoticeType.Group,
			NoticeSource: constant.NoticeSource.System,
			Extra:        extra,
		})
	}
	_ = basicDao.NoticeDao.CreateBatch(db.RDB, notices)
	notifyGroupChange(userId, param.GroupId, "group_dissolved", memberIds)
	return nil
}

func (s groupService) IsOwnerUser(groupId string, userId string) bool {
	group := basicDao.GroupDao.GetGroupById(db.RDB, groupId)
	if group == nil || group.OwnerUserID != userId {
		return false
	}
	return true
}

func (s groupService) IsGroupMember(groupId string, userId string) bool {
	member := basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(db.RDB, groupId, userId)
	if member == nil {
		return false
	}
	return true
}

func (s groupService) InviteMember(userId string, param *basicParam.GroupInviteMemberParam) error {
	var friendIds []string
	err := changeGroup(param.GroupId, func(tx *gorm.DB, group *basicModel.Group) error {
		if basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, userId) == nil {
			return errors.New("param.error")
		}
		for _, id := range uniqueInvitees(userId, param.GroupMemberList) {
			if !basicDao.ContactsDao.IsFriendBothOr(tx, userId, id) || basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, id) != nil {
				continue
			}
			err := basicDao.GroupMemberDao.Create(tx, &basicModel.GroupMember{
				ID:         utils.GenerateSfIDString(),
				GroupID:    param.GroupId,
				UserID:     id,
				MemberRole: constant.MemberRole.Member,
			})
			if err != nil {
				return err
			}
			if err := createGroupContactIfNotExist(tx, id, param.GroupId); err != nil {
				return err
			}
			friendIds = append(friendIds, id)
		}
		if len(friendIds) == 0 {
			return nil
		}
		if err := pendingGroupRequests(tx, group.ID).Where("user_id IN ?", friendIds).Update("status", constant.ApplyStatus.Agree).Error; err != nil {
			return err
		}
		//更新群员数量
		if err := basicDao.GroupDao.UpdateMemberNum(tx, param.GroupId); err != nil {
			return err
		}
		return nil
	})
	if err == nil && len(friendIds) > 0 {
		notifyGroupChange(userId, param.GroupId, "group_joined", friendIds)
		notifyGroupRoster(userId, param.GroupId, friendIds...)
	}
	return err
}

func (s groupService) RemoveMember(userId string, param *basicParam.GroupRemoveMemberParam) error {
	var removedIds []string
	err := changeGroup(param.GroupId, func(tx *gorm.DB, group *basicModel.Group) error {
		admin := basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, userId)
		isOwner := group.OwnerUserID == userId
		if admin == nil || (!isOwner && admin.MemberRole != constant.MemberRole.Admin) {
			return errors.New("param.error")
		}
		for _, id := range uniqueInvitees(userId, param.GroupMemberList) {
			target := basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, id)
			if target == nil || id == group.OwnerUserID || (!isOwner && target.MemberRole != constant.MemberRole.Member) {
				continue
			}
			if err := basicDao.GroupMemberDao.UnscopedRemoveMember(tx, param.GroupId, id); err != nil {
				return err
			}
			// 删除通讯录
			if err := basicDao.ContactsDao.DeleteGroupContact(tx, id, param.GroupId); err != nil {
				return err
			}
			// 删除聊天列表
			if err := basicDao.ChatDao.DeleteGroupChat(tx, id, param.GroupId); err != nil {
				return err
			}
			removedIds = append(removedIds, id)
		}
		if len(removedIds) == 0 {
			return nil
		}
		if err := pendingGroupRequests(tx, group.ID).Where("user_id IN ?", removedIds).Update("status", constant.ApplyStatus.Cancel).Error; err != nil {
			return err
		}
		//更新群员数量
		if err := basicDao.GroupDao.UpdateMemberNum(tx, param.GroupId); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 给被移除成员发送通知（失败不影响主流程）
	if len(removedIds) > 0 {
		extra, _ := json.Marshal(basicModel.GroupNoticeExtra{
			GroupID: param.GroupId,
			Status:  constant.GroupNoticeStatus.Remove,
		})
		var notices []*basicModel.Notice
		for _, memberId := range removedIds {
			notices = append(notices, &basicModel.Notice{
				ID:           utils.GenerateSfIDString(),
				UserID:       memberId,
				SenderID:     "system",
				Type:         constant.NoticeType.Group,
				NoticeSource: constant.NoticeSource.System,
				Extra:        extra,
			})
		}
		_ = basicDao.NoticeDao.CreateBatch(db.RDB, notices)
		notifyGroupChange(userId, param.GroupId, "group_removed", removedIds)
		notifyGroupRoster(userId, param.GroupId)
	}
	return nil
}

func (s groupService) TransferOwner(userId string, param *basicParam.GroupTransferOwnerParam) error {
	err := changeGroup(param.GroupId, func(tx *gorm.DB, group *basicModel.Group) error {
		if group.OwnerUserID != userId || basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, param.NewOwnerId) == nil {
			return errors.New("param.error")
		}
		// 转让群主
		if err := basicDao.GroupDao.UpdateOwnerUserId(tx, param.GroupId, param.NewOwnerId); err != nil {
			return err
		}
		// 新群主设为管理员
		if err := basicDao.GroupMemberDao.UpdateMemberRole(tx, param.GroupId, param.NewOwnerId, constant.MemberRole.Admin); err != nil {
			return err
		}
		return nil
	})
	if err == nil {
		notifyGroupRoster(userId, param.GroupId)
	}
	return err
}

func (s groupService) LeaveGroup(userId string, param *basicParam.GroupLeaveParam) error {
	var adminIds []string
	err := changeGroup(param.GroupId, func(tx *gorm.DB, group *basicModel.Group) error {
		if group.OwnerUserID == userId || basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(tx, group.ID, userId) == nil {
			return errors.New("param.error")
		}
		// 移除群成员
		if err := basicDao.GroupMemberDao.UnscopedRemoveMember(tx, param.GroupId, userId); err != nil {
			return err
		}
		adminIds = basicDao.GroupMemberDao.GetAdminUserIdsByGroupId(tx, param.GroupId)
		if err := pendingGroupRequests(tx, group.ID).Where("user_id = ?", userId).Update("status", constant.ApplyStatus.Cancel).Error; err != nil {
			return err
		}
		// 更新群员数量
		if err := basicDao.GroupDao.UpdateMemberNum(tx, param.GroupId); err != nil {
			return err
		}
		// 删除通讯录
		if err := basicDao.ContactsDao.DeleteGroupContact(tx, userId, param.GroupId); err != nil {
			return err
		}
		// 删除聊天列表
		if err := basicDao.ChatDao.DeleteGroupChat(tx, userId, param.GroupId); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 通知群管理员（失败不影响主流程）
	extra, _ := json.Marshal(basicModel.GroupNoticeExtra{
		GroupID:     param.GroupId,
		Status:      constant.GroupNoticeStatus.Leave,
		LeaveUserID: userId,
	})
	var notices []*basicModel.Notice
	for _, adminId := range adminIds {
		if adminId == userId {
			continue
		}
		notices = append(notices, &basicModel.Notice{
			ID:           utils.GenerateSfIDString(),
			UserID:       adminId,
			SenderID:     "system",
			Type:         constant.NoticeType.Group,
			NoticeSource: constant.NoticeSource.System,
			Extra:        extra,
		})
	}
	_ = basicDao.NoticeDao.CreateBatch(db.RDB, notices)
	notifyGroupChange(userId, param.GroupId, "group_left", []string{userId})
	notifyGroupRoster(userId, param.GroupId)
	return nil
}

func (s groupService) SetAdmin(userId string, param *basicParam.GroupSetAdminParam) error {
	err := changeGroup(param.GroupId, func(tx *gorm.DB, group *basicModel.Group) error {
		if group.OwnerUserID != userId {
			return errors.New("param.error")
		}
		for _, id := range uniqueInvitees(group.OwnerUserID, param.AddAdminList) {
			if err := basicDao.GroupMemberDao.UpdateMemberRole(tx, group.ID, id, constant.MemberRole.Admin); err != nil {
				return err
			}
		}
		for _, id := range uniqueInvitees(group.OwnerUserID, param.RemoveAdminList) {
			if err := tx.Model(&basicModel.GroupMember{}).
				Where("group_id = ? AND user_id = ? AND member_role = ?", group.ID, id, constant.MemberRole.Admin).
				Update("member_role", constant.MemberRole.Member).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		notifyGroupRoster(userId, param.GroupId)
	}
	return err
}

func (s groupService) isGroupRole(groupId string, userId string, role string) bool {
	member := basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(db.RDB, groupId, userId)
	if member == nil {
		return false
	}
	return member.MemberRole == role
}

func (s groupService) IsGroupAdmin(groupId string, userId string) bool {
	return s.isGroupRole(groupId, userId, constant.MemberRole.Admin)
}

func (s groupService) GetMemberUserIdsByGroupId(groupId string) []string {
	members, err := basicDao.GroupMemberDao.GetMemberUserIdsByGroupId(db.RDB, groupId)
	if err != nil {
		return []string{}
	}
	return members
}

func (s groupService) SearchByKeyword(param *basicParam.GroupSearchParam) (*response.PageResult[*basicModel.Group], error) {
	tx := basicDao.GroupDao.SearchByKeyword(db.RDB, param.Keyword)
	return response.Paginate[*basicModel.Group](tx, param.PageQuery)
}

func (s groupService) UpdateAvatar(userId string, groupId string, avatarUrl string) error {
	if !s.IsOwnerUser(groupId, userId) {
		return errors.New("param.error")
	}
	return basicDao.GroupDao.UpdateAvatar(db.RDB, groupId, avatarUrl)
}

func (s groupService) GetGroupAvatar(groupId string) interface{} {
	group := basicDao.GroupDao.GetGroupById(db.RDB, groupId)
	if group == nil {
		return ""
	}
	return group.Avatar
}

func (s groupService) GroupMemberList(userId string, param *basicParam.GroupMemberListParam) ([]*basicModel.GroupMember, error) {
	if !s.IsGroupMember(param.GroupId, userId) {
		return nil, errors.New("param.error")
	}
	tx := basicDao.GroupMemberDao.BuildGroupMemberQuery(db.RDB, param.GroupId)
	tx = tx.Order("group_user_level DESC")
	var members []*basicModel.GroupMember
	if err := tx.Find(&members).Error; err != nil {
		return nil, err
	}
	return members, nil
}

func (s groupService) UpdateInfo(userId string, param *basicParam.GroupUpdateInfoParam) error {
	if !s.IsOwnerUser(param.GroupId, userId) {
		return errors.New("param.error")
	}
	fields := map[string]interface{}{}
	if param.Name != "" {
		fields["name"] = param.Name
	}
	fields["describe"] = param.Describe
	fields["tag"] = param.Tag
	return basicDao.GroupDao.UpdateInfo(db.RDB, param.GroupId, fields)
}

func (s groupService) GroupInfo(userId string, groupId string) *result.GroupInfoResult {
	group := basicDao.GroupDao.GroupInfoById(db.RDB, userId, groupId)
	if group == nil {
		return nil
	}
	group.GroupNoticeContent = basicDao.GroupNoticeDao.GetLatestContentByGroupId(db.RDB, groupId)
	currentMember := basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(db.RDB, groupId, userId)
	//获取top6群成员
	tx := basicDao.GroupMemberDao.BuildGroupMemberQuery(db.RDB, groupId)
	pages, err := response.Paginate[*basicModel.GroupMember](tx, request.PageQuery{
		Page:      1,
		PageSize:  6,
		SortBy:    "group_user_level",
		SortOrder: "desc",
	})
	if err != nil {
		return nil
	}
	return &result.GroupInfoResult{
		Info:          group,
		CurrentMember: currentMember,
		Tops:          pages.Records,
	}
}

func (s groupService) NoticeList(userId string, param *basicParam.GroupNoticeListParam) ([]*basicModel.GroupNotice, error) {
	if !s.IsGroupMember(param.GroupId, userId) {
		return nil, errors.New("param.error")
	}
	return basicDao.GroupNoticeDao.ListByGroupId(db.RDB, param.GroupId)
}

func (s groupService) NoticeAdd(userId string, param *basicParam.GroupNoticeAddParam) error {
	if !s.isGroupRole(param.GroupId, userId, constant.MemberRole.Admin) {
		return errors.New("param.error")
	}
	return db.RDB.Transaction(func(tx *gorm.DB) error {
		if param.IsTop {
			if err := basicDao.GroupNoticeDao.ResetIsTopByGroupId(tx, param.GroupId); err != nil {
				return err
			}
		}
		return basicDao.GroupNoticeDao.Create(tx, &basicModel.GroupNotice{
			ID:              utils.GenerateSfIDString(),
			GroupID:         param.GroupId,
			PublisherUserID: userId,
			Content:         param.Content,
			IsTop:           param.IsTop,
		})
	})
}

func (s groupService) NoticeUpdate(userId string, param *basicParam.GroupNoticeUpdateParam) error {
	notice := basicDao.GroupNoticeDao.GetById(db.RDB, param.NoticeId)
	if notice == nil {
		return errors.New("common.data-not-exist")
	}
	if !s.isGroupRole(notice.GroupID, userId, constant.MemberRole.Admin) {
		return errors.New("param.error")
	}
	fields := map[string]interface{}{}
	if param.Content != "" {
		fields["content"] = param.Content
	}
	if param.IsTop != nil && *param.IsTop {
		fields["is_top"] = true
	} else if param.IsTop != nil {
		fields["is_top"] = false
	}
	if len(fields) == 0 {
		return nil
	}
	return db.RDB.Transaction(func(tx *gorm.DB) error {
		if param.IsTop != nil && *param.IsTop {
			if err := basicDao.GroupNoticeDao.ResetIsTopByGroupId(tx, notice.GroupID); err != nil {
				return err
			}
		}
		return basicDao.GroupNoticeDao.Update(tx, param.NoticeId, fields)
	})
}

func (s groupService) NoticeDelete(userId string, param *basicParam.GroupNoticeDeleteParam) error {
	notice := basicDao.GroupNoticeDao.GetById(db.RDB, param.NoticeId)
	if notice == nil {
		return errors.New("common.data-not-exist")
	}
	if !s.isGroupRole(notice.GroupID, userId, constant.MemberRole.Admin) {
		return errors.New("param.error")
	}
	return basicDao.GroupNoticeDao.DeleteById(db.RDB, param.NoticeId)
}

func (s groupService) UpdateNickName(userId string, param *basicParam.GroupUpdateNickNameParam) error {
	if !s.IsGroupMember(param.GroupId, userId) {
		return errors.New("param.error")
	}
	return basicDao.GroupMemberDao.UpdateGroupNickName(db.RDB, param.GroupId, userId, param.GroupNickName)
}

func (s groupService) GroupMemberInfo(userId string, param *basicParam.GroupMemberInfoParam) (*basicModel.GroupMember, error) {
	if !s.IsGroupMember(param.GroupId, userId) {
		return nil, errors.New("param.error")
	}
	member := basicDao.GroupMemberDao.GetGroupMemberByGroupIdAndUserId(db.RDB, param.GroupId, param.UserId)
	if member == nil {
		return nil, errors.New("common.data-not-exist")
	}
	return member, nil
}
