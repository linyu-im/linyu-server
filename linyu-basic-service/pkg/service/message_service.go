package service

import (
	"fmt"
	"log/slog"
	"time"

	basicDao "github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	basicParam "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/localtime"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/response"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
)

var MessageService = newMessageService()

func newMessageService() *messageService {
	return &messageService{}
}

type messageService struct {
	// 由同进程网关启动时绑定。分离部署时继续只用 HTTP。
	TryHistoryReply func(userID, key string, page any)
}

func saveDelivery(tx *gorm.DB, item *delivery, candidate *basicModel.Message, previewTime *time.Duration) (*basicModel.Message, error) {
	message := item.message
	*candidate = *message
	if message.ClientMsgId != "" && message.ID == "" && tx.Dialector.Name() == "mysql" {
		matches, head, err := basicDao.MessageDao.DeliveryState(tx, message.SessionID, [][]any{{message.FromID, message.ClientMsgId}})
		if err != nil {
			return nil, err
		}
		if len(matches) > 0 {
			return matches[0], nil
		}
		candidate.ID, err = basicDao.MessageDao.NextIDAfter(head)
		if err != nil {
			return nil, err
		}
	} else if message.ClientMsgId != "" {
		previous, err := basicDao.MessageDao.FindByClientID(tx, message)
		if err != nil || previous != nil {
			return previous, err
		}
	}
	// 每次重试都重新取号和回填时间。批内查重也能看到此前插入的消息。
	if candidate.ID == "" {
		id, err := basicDao.MessageDao.NextID(tx, message.SessionID)
		if err != nil {
			return nil, err
		}
		candidate.ID = id
	}
	if err := basicDao.MessageDao.Create(tx, candidate); err != nil {
		return nil, err
	}
	for i, r := range item.recipients {
		if item.mentionTargets[r.UserID] {
			item.recipients[i].MentionID = candidate.ID
		}
	}
	return nil, applyPreviews(tx, candidate, item.recipients, previewTime)
}

// 本地总线已异步分发。外部总线可能阻塞，限制并行数，故障时由客户端增量补拉兜底。
var pendingPublishes = make(chan struct{}, 128)

func publishDelivery(bus eventbus.EventBus, data event.WsDataEvent) {
	if local, ok := bus.(*eventbus.LocalEventBus); ok {
		// LocalEventBus.Publish 仅派发本地回调，不执行网络 I/O。
		_ = local.Publish(data)
		return
	}
	select {
	case pendingPublishes <- struct{}{}:
	default:
		slog.Warn("推送繁忙，已保存的消息等待客户端补拉", "messageId", data.Data.SeqId)
		return
	}
	go func() {
		defer func() { <-pendingPublishes }()
		// 沿用相同的消息序号，客户端可以去重。不要重放数据库事务。
		for attempt, delay := range [...]time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond} {
			time.Sleep(delay)
			if err := bus.Publish(data); err != nil {
				slog.Warn("消息已保存，推送失败", "messageId", data.Data.SeqId, "attempt", attempt+1, "error", err)
				continue
			}
			return
		}
	}()
}

func (s messageService) SendMessageToSession(currentUserId string, message *basicModel.Message) (*basicModel.Message, error) {
	q := acquireWriter(message.SessionID)
	defer q.release(message.SessionID)
	return q.sendToSession(currentUserId, message, nil)
}

func (q *sendPermit) sendToSession(currentUserId string, message *basicModel.Message, mentions []basicParam.MessageMention) (*basicModel.Message, error) {
	if message.SceneType == constant.SceneType.Group {
		q.membership.RLock()
		defer q.membership.RUnlock()
	}
	recipients, err := ChatService.messageRecipients(currentUserId, message, q.sessionWriter)
	if err != nil {
		return nil, err
	}
	item := &delivery{userID: currentUserId, message: message, recipients: recipients}
	if message.MsgType == constant.MessageType.Text {
		message.Content, item.mentionTargets, err = textWithMentions(message, mentions, recipients)
		if err != nil {
			return nil, err
		}
	}
	return q.submit(item)
}

func (item *delivery) publish() {
	currentUserId, message, recipients := item.userID, item.message, item.recipients
	// 提交后才发布，确保收到推送时消息和会话均已可见。
	toUserIds := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		toUserIds = append(toUserIds, recipient.UserID)
	}
	publishDelivery(eventbus.GlobalBus, event.WsDataEvent{
		FromUserId: currentUserId,
		ToUserIds:  toUserIds,
		Data: &event.WsData{
			SeqId:   message.ID,
			Type:    constant.WsDataType.Message,
			Content: message,
		},
	})
}

func (s messageService) SendMessage(userId string, param *basicParam.SendMessageToUserParam) (*basicModel.Message, error) {
	content, err := basicModel.ParseMsgContent(param.MsgType, param.Content)
	if err != nil {
		return nil, err
	}
	q := acquireWriter(param.SessionId)
	defer q.release(param.SessionId)
	sceneType := utils.GetSessionSceneType(param.SessionId)
	var toId string
	if sceneType == constant.SceneType.Group {
		toId = utils.GetGroupIdFromSessionID(param.SessionId)
	} else {
		sceneType, toId, err = s.VerifySessionSceneType(userId, param.SessionId)
	}
	message := &basicModel.Message{
		SessionID:      param.SessionId,
		ClientMsgId:    param.ClientMsgId,
		FromID:         userId,
		ToID:           toId,
		SceneType:      sceneType,
		Content:        param.Content,
		KeywordContent: content.GetKeywordContent(),
		MsgType:        param.MsgType,
		FromType:       constant.MessageFromType.User,
		IsShowTime:     param.IsShowTime,
		QuoteMsgId:     param.QuoteMsgId,
	}
	if err == nil {
		result, sendErr := q.sendToSession(userId, message, param.Mentions)
		if sendErr != errInvalidGroupMember {
			return result, sendErr
		}
		err = sendErr
	}
	// 仅会话校验未通过才生成原有的失败预览，数据库错误直接返回。
	message.ID = utils.GenerateSfIDString()
	message.CreatedAt = localtime.Now()
	message.Status = "failed"
	message.FailReason = err.Error()
	// 已离开或解散的群不能因为旧页面重试而重新出现在会话列表。
	if sceneType != constant.SceneType.Group {
		_ = ChatService.SaveOrUpdate(userId, message.ToID, message)
	}
	return message, nil
}

func (s messageService) GetMessageBySessionId(sessionId string, num int) []*basicModel.Message {
	return basicDao.MessageDao.GetLatestMessagesBySessionID(db.RDB, sessionId, num)
}

func (s messageService) VerifySessionSceneType(userId, session string) (string, string, error) {
	switch utils.GetSessionSceneType(session) {
	case constant.SceneType.User:
		toId := utils.GetPeerIdFromUserSession(session, userId)
		if toId == "" {
			return constant.SceneType.User, "", fmt.Errorf("param.error")
		}
		if toId == userId {
			return constant.SceneType.User, userId, nil
		}
		// 判断自己是否是对方好友
		if ContactsService.IsFriend(toId, userId) {
			return constant.SceneType.User, toId, nil
		}
		return constant.SceneType.User, toId, fmt.Errorf("basic.contacts.you-no-other-friend")
	case constant.SceneType.Group:
		groupId := utils.GetGroupIdFromSessionID(session)
		if groupId == "" {
			return constant.SceneType.Group, "", fmt.Errorf("param.error")
		}
		if GroupService.IsGroupMember(groupId, userId) {
			return constant.SceneType.Group, groupId, nil
		}
		return constant.SceneType.Group, groupId, fmt.Errorf("param.error")
	default:
		return "", "", fmt.Errorf("param.error")
	}
}

func (s messageService) MessageList(userId string, param *basicParam.MessageListParam) ([]*basicModel.Message, error) {
	_, _, err := s.VerifySessionSceneType(userId, param.SessionId)
	if err != nil {
		return nil, err
	}
	// 回执丢失时只核对本人该次发送，不重放请求，也不推进普通历史游标。
	if param.ClientMsgId != "" {
		confirmed, err := basicDao.MessageDao.FindByClientID(db.RDB, &basicModel.Message{
			SessionID: param.SessionId, FromID: userId, ClientMsgId: param.ClientMsgId,
		})
		if err != nil {
			return nil, err
		}
		// 只复制成功的查证结果。空数组表示本次确实查无记录，鉴权或查询错误不能当作未命中。
		matches := []*basicModel.Message{}
		if confirmed != nil {
			matches = append(matches, confirmed)
		}
		if s.TryHistoryReply != nil && param.RecoveryKey != "" {
			s.TryHistoryReply(userId, param.RecoveryKey, matches)
		}
		return matches, nil
	}
	messages, err := basicDao.MessageDao.ListMessagesBySessionIDSinceMsgID(db.RDB, param.SessionId, param.SinceMsgId, param.Limit)
	if err != nil {
		return nil, err
	}
	if s.TryHistoryReply != nil && param.RecoveryKey != "" && param.Limit > 0 && param.Limit <= 400 && len(messages) > 0 {
		s.TryHistoryReply(userId, param.RecoveryKey, messages)
	}
	return messages, nil
}

func (s messageService) MessagePage(userId string, param *basicParam.MessagePageParam) (*response.PageResult[*basicModel.Message], error) {
	var sessionId string
	if ContactsService.IsFriendBothOr(userId, param.ToId) {
		sessionId = utils.GenerateSessionID(userId, param.ToId, constant.SceneType.User)
	} else if GroupService.IsGroupMember(param.ToId, userId) {
		sessionId = utils.GenerateSessionID(userId, param.ToId, constant.SceneType.Group)
	} else {
		return nil, fmt.Errorf("param.error")
	}
	messages, total, err := basicDao.MessageDao.PageMessagesBySessionID(db.RDB, sessionId, param.Page, param.PageSize)
	if err != nil {
		return nil, err
	}
	if param.Page <= 0 {
		param.Page = 1
	}
	if param.PageSize <= 0 {
		param.PageSize = 10
	}
	totalPage := int(total) / param.PageSize
	if int(total)%param.PageSize > 0 {
		totalPage++
	}
	result := &response.PageResult[*basicModel.Message]{
		Records:   messages,
		Total:     total,
		Page:      param.Page,
		PageSize:  param.PageSize,
		TotalPage: totalPage,
	}
	return result, nil
}

func (s messageService) ForwardMessage(currentUserId string, param *basicParam.ForwardMessageParam) error {
	content, err := basicModel.ParseMsgContent(param.Message.MsgType, param.Message.Content)
	if err != nil {
		return err

	}
	for _, peerInfo := range param.ToPeerInfo {
		message := &basicModel.Message{
			FromID:         currentUserId,
			ToID:           peerInfo.PeerId,
			Content:        param.Message.Content,
			MsgType:        param.Message.MsgType,
			KeywordContent: content.GetKeywordContent(),
			SceneType:      peerInfo.PeerSceneType,
			FromType:       constant.MessageFromType.User,
		}
		message.SessionID = utils.GenerateSessionID(currentUserId, peerInfo.PeerId, peerInfo.PeerSceneType)
		if message.SessionID == "" {
			return fmt.Errorf("param.error")
		}
		if _, err := s.SendMessageToSession(currentUserId, message); err != nil {
			return err
		}
	}
	return nil
}
