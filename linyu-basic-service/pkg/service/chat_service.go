package service

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	basicDao "github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	basicParam "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event/eventbus"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
)

var ChatService = newChatService()

func newChatService() *chatService {
	return &chatService{}
}

type chatService struct{}

// SQLite 只允许一个写事务。只串行本服务的聊天写入，保留读连接池及其他业务的配置。
var sqliteChatWriter sync.Mutex

// fn 仅做数据库操作。只有 MySQL 明确回滚整个事务的 1213 允许重试。
func chatWrite(fn func(*gorm.DB) error) error {
	switch db.RDB.Dialector.Name() {
	case "sqlite":
		sqliteChatWriter.Lock()
		defer sqliteChatWriter.Unlock()
	case "mysql":
		// 发送按消息、会话顺序加锁。已读的 COUNT 子查询使用一致性读，
		// 避免先锁会话再等待在途消息的共享锁，形成反向锁等待。
		opts := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
		const maxAttempts = 3
		for attempt := 1; ; attempt++ {
			err := db.RDB.Transaction(fn, opts)
			if err == nil || attempt == maxAttempts || !isMySQLDeadlock(err) {
				return err
			}
			time.Sleep(time.Duration(attempt) * 5 * time.Millisecond)
		}
	}
	return db.RDB.Transaction(fn)
}

func isMySQLDeadlock(err error) bool {
	var driverErr *mysql.MySQLError
	return errors.As(err, &driverErr) && driverErr.Number == 1213
}

func (s *chatService) ChatList(userId string) ([]*basicModel.Chat, error) {
	list, err := basicDao.ChatDao.ContactsChatList(db.RDB, userId)
	return list, err
}

var errInvalidGroupMember = errors.New("param.error")

// 在事务开始前读取在线状态，避免将缓存往返时间计入数据库持锁时间。
func (s *chatService) messageRecipients(userId string, message *basicModel.Message, writer *sessionWriter) ([]basicDao.ChatRecipient, error) {
	var recipients []basicDao.ChatRecipient
	switch message.SceneType {
	case constant.SceneType.User:
		peerID := utils.GetPeerIdFromUserSession(message.SessionID, userId)
		if peerID == "" {
			return nil, errors.New("param.error")
		}
		recipients = append(recipients, basicDao.ChatRecipient{UserID: userId, PeerID: peerID})
		if userId != peerID {
			recipients = append(recipients, basicDao.ChatRecipient{UserID: peerID, PeerID: userId, Incoming: 1, Active: s.legacyAutoRead(peerID, message.SessionID)})
		}
	case constant.SceneType.Group:
		groupID := utils.GetGroupIdFromSessionID(message.SessionID)
		if groupID == "" {
			return nil, errInvalidGroupMember
		}
		members, chatIDs, err := writer.deliveryMembers(groupID, message.SessionID)
		if err != nil {
			return nil, err
		}
		// 发件人鉴权与收件人列表使用同一次查询，不缓存成员权限。
		if !slices.Contains(members, userId) {
			return nil, errInvalidGroupMember
		}
		seen := make(map[string]bool, len(members))
		for _, id := range members {
			if seen[id] {
				continue
			}
			seen[id] = true
			target := basicDao.ChatRecipient{UserID: id, PeerID: groupID, ChatID: chatIDs[id]}
			if id != userId {
				target.Incoming = 1
				target.Active = s.legacyAutoRead(id, message.SessionID)
			}
			recipients = append(recipients, target)
		}
	default:
		return nil, errors.New("param.error")
	}
	return recipients, nil
}

// 桌面端按窗口已展示的消息 ID 确认已读。断网、切换会话时，缓存的
// 活跃标记可能已过时，不能据此清除未读。其他端沿用原有协议。
func (s *chatService) legacyAutoRead(userId string, sessionId string) bool {
	if sessionId == "" {
		return false
	}

	devices, err := db.CacheDB.SMembers(fmt.Sprintf(constant.RedisKey.UserOnline, userId))
	if err != nil || len(devices) == 0 {
		return false
	}
	for _, device := range devices {
		if device == constant.Device.Desktop {
			continue
		}
		var activeSessionIds []string
		err := db.CacheDB.GetObject(
			fmt.Sprintf(constant.RedisKey.UserActiveSession, userId, device),
			&activeSessionIds,
		)
		if err != nil {
			continue
		}
		for _, activeSessionId := range activeSessionIds {
			if activeSessionId == sessionId {
				return true
			}
		}
	}
	return false
}

func (s *chatService) SaveOrUpdate(userId, peerId string, message *basicModel.Message) error {
	return chatWrite(func(tx *gorm.DB) error {
		return basicDao.ChatDao.ApplyMessage(tx, message, []basicDao.ChatRecipient{{UserID: userId, PeerID: peerId}})
	})
}

func (s *chatService) ChatCreate(userId string, param *basicParam.ChatCreateParam) (*basicModel.Chat, error) {
	if !constant.SceneType.Validate(param.SceneType) {
		return nil, errors.New("param.type-not-exist")
	}
	if param.SceneType == constant.SceneType.Group {
		sessionID := utils.GenerateGroupSessionID(param.PeerId)
		q := acquireWriter(sessionID)
		defer q.release(sessionID)
		q.membership.Lock()
		defer q.membership.Unlock()
		if !GroupService.IsGroupMember(param.PeerId, userId) {
			return nil, errInvalidGroupMember
		}
	}
	chat, err := basicDao.ChatDao.GetChatByUserAndPeer(db.RDB, userId, param.PeerId)
	if err != nil || chat != nil {
		return chat, err
	}
	chat = &basicModel.Chat{
		ID:        utils.GenerateSfIDString(),
		UserID:    userId,
		SessionID: utils.GenerateSessionID(userId, param.PeerId, param.SceneType),
		PeerID:    param.PeerId,
		SceneType: param.SceneType,
	}
	err = basicDao.ChatDao.Create(db.RDB, chat)
	if err != nil {
		return nil, err
	}
	return chat, nil
}

// 仅通知本人已登录的设备重新读取会话，避免乱序通知覆盖较新的状态。
func notifyChatChange(userID, chatID, kind string) {
	_ = eventbus.GlobalBus.Publish(event.WsDataEvent{
		FromUserId: userID, ToUserIds: []string{userID},
		Data: &event.WsData{
			SeqId: utils.GenerateSfIDString(), Type: constant.WsDataType.Notify,
			Content: map[string]string{"action": "chat_changed", "kind": kind, "chatId": chatID},
		},
	})
}

func (s *chatService) SetTop(userId string, param *basicParam.ChatSetTopParam) error {
	err := basicDao.ChatDao.SetIsTopByIdAndUserId(db.RDB, param.IsTop, userId, param.ChatId)
	if err == nil {
		notifyChatChange(userId, param.ChatId, "top")
	}
	return err
}

func (s *chatService) SetMute(userId string, param *basicParam.ChatMuteParam) error {
	err := basicDao.ChatDao.SetIsMuteByIdAndUserId(db.RDB, param.IsMute, userId, param.ChatId)
	if err == nil {
		notifyChatChange(userId, param.ChatId, "mute")
	}
	return err
}

func (s *chatService) ChatDelete(userId string, param *basicParam.ChatDeleteParam) error {
	deleted, err := basicDao.ChatDao.DeleteByIdAndUserId(db.RDB, userId, param.ChatId)
	if err == nil && deleted {
		notifyChatChange(userId, param.ChatId, "delete")
	}
	return err
}

func (s *chatService) MarkRead(userId string, param *basicParam.ChatMarkReadParam) error {
	changed, err := s.advanceRead(userId, param)
	if err == nil && changed {
		notifyChatChange(userId, param.ChatId, "read")
	}
	return err
}

func (s *chatService) advanceRead(userId string, param *basicParam.ChatMarkReadParam) (bool, error) {
	if db.RDB.Dialector.Name() == "mysql" {
		// 并发新消息或其他端已读会使快照失效。重查一次，持续竞争时
		// 回到原来的读已提交事务，不能跳过本次已读或覆盖更新的未读。
		for range 2 {
			done, changed, err := basicDao.ChatDao.TryMarkRead(db.RDB, userId, param.ChatId, param.LastReadId)
			if isMySQLDeadlock(err) {
				break
			}
			if done || err != nil {
				return changed, err
			}
		}
	}
	var changed bool
	err := chatWrite(func(tx *gorm.DB) error {
		var writeErr error
		changed, writeErr = basicDao.ChatDao.AdvanceRead(tx, userId, param.ChatId, param.LastReadId)
		return writeErr
	})
	return changed, err
}

func (s *chatService) SetActiveSession(userId string, device string, activeSessionIds []string) error {
	key := fmt.Sprintf(constant.RedisKey.UserActiveSession, userId, device)
	if len(activeSessionIds) == 0 {
		return db.CacheDB.Del(key)
	}
	return db.CacheDB.SetObject(key, activeSessionIds, 0)
}
