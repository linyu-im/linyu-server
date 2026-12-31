package dao

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/localtime"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ChatDao = newChatDao()

func newChatDao() *chatDao {
	return &chatDao{}
}

type chatDao struct{}

func (d *chatDao) ChatList(db *gorm.DB, userId string) ([]*basicModel.Chat, error) {
	var chatList []*basicModel.Chat
	if err := db.Model(&basicModel.Chat{}).
		Where("user_id = ?", userId).
		Order("is_top DESC, updated_at DESC").
		Find(&chatList).Error; err != nil {
		return nil, err
	}
	return chatList, nil
}

func (d *chatDao) ContactsChatList(db *gorm.DB, userId string) ([]*basicModel.Chat, error) {
	// Scan leaves the destination untouched for zero rows. Return [] so clients
	// can replace their last cached conversation after a delete on another device.
	chatList := make([]*basicModel.Chat, 0)

	err := db.Table("t_chat AS c").
		Select(`
			c.*,
			ct.remark AS peer_remark,
			ct.is_top AS peer_is_top,
			ct.is_mute AS peer_is_mute,
			CASE WHEN c.scene_type = 'user' THEN u.username ELSE g.name END AS peer_name,
			CASE WHEN c.scene_type = 'user' THEN u.avatar ELSE g.avatar END AS peer_avatar
		`).
		Joins("LEFT JOIN t_contacts ct ON ct.user_id = c.user_id AND ct.peer_id = c.peer_id AND ct.deleted_at IS NULL").
		Joins("LEFT JOIN t_user u ON u.id = c.peer_id AND u.deleted_at IS NULL").
		Joins("LEFT JOIN t_group g ON g.id = c.peer_id AND g.deleted_at IS NULL").
		Where("c.user_id = ? AND c.deleted_at IS NULL", userId).
		// 旧版本在退群后重试发送可能留下失败预览，不能据此重新展示失效的群。
		Where(`c.scene_type <> 'group' OR (g.id IS NOT NULL AND EXISTS (
			SELECT 1 FROM t_group_member gm WHERE gm.group_id = c.peer_id
			AND gm.user_id = c.user_id AND gm.deleted_at IS NULL
		))`).
		Order("ct.is_top DESC, c.updated_at DESC").
		Scan(&chatList).Error

	if err != nil {
		return nil, err
	}

	return chatList, nil
}

func (d *chatDao) GetChatByIdAndUserId(db *gorm.DB, userId string, chatId string) (*basicModel.Chat, error) {
	result := &basicModel.Chat{}
	if err := db.First(result, "id = ? AND user_id = ?", chatId, userId).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return result, nil
}

func (d *chatDao) GetChatByUserAndPeer(db *gorm.DB, userId string, peerId string) (*basicModel.Chat, error) {
	result := &basicModel.Chat{}
	if err := db.First(result, "user_id = ? AND peer_id = ?", userId, peerId).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return result, nil
}

func (d *chatDao) Create(db *gorm.DB, chat *basicModel.Chat) error {
	if err := db.Create(chat).Error; err != nil {
		return err
	}
	return nil
}

type ChatRecipient struct {
	UserID, PeerID string
	ChatID         string
	MentionID      string
	Incoming       int
	Active         bool
}

// 同一批消息中，发言人只累计其他成员的消息。把相同增量的成员归组，
// 每个分块只更新一次，常见的单一增量仍使用简单加法。
func unreadIncrement(targets []ChatRecipient) ([]string, clause.Expr) {
	users := make([]string, 0, len(targets))
	groups := make(map[int][]string)
	common := targets[0].Incoming
	for _, target := range targets {
		users = append(users, target.UserID)
		n := target.Incoming
		groups[n] = append(groups[n], target.UserID)
		if len(groups[n]) > len(groups[common]) {
			common = n
		}
	}
	if len(groups) == 1 {
		return users, gorm.Expr("unread_num + ?", common)
	}
	expr := "unread_num + CASE"
	var args []any
	for count, ids := range groups {
		if count != common {
			expr += " WHEN user_id IN ? THEN ?"
			args = append(args, ids, count)
		}
	}
	return users, gorm.Expr(expr+" ELSE ? END", append(args, common)...)
}

// ApplyMessage 在消息事务内按会话批量写入。只读取必要的列，避免大群逐个查询并反序列化完整预览。
func (d *chatDao) ApplyMessage(tx *gorm.DB, message *basicModel.Message, recipients []ChatRecipient) error {
	if len(recipients) > 0 && len(recipients) <= 500 && recipients[0].ChatID != "" {
		keys := make([]string, 0, len(recipients))
		for _, r := range recipients {
			if r.ChatID == "" {
				return applyWithLockedChats(tx, message, recipients)
			}
			keys = append(keys, r.ChatID)
		}
		// 聊天行的主键只作提示，更新仍校验会话和收件人。直到这里才持有聊天行锁。
		changed, err := updatePreviews(tx, message, recipients, keys)
		if err != nil || changed == int64(len(keys)) {
			return err
		}
		// 预查后可能删除、重建会话，MySQL 也可能对值未变的行报告零。
		// 已匹配的行由 UPDATE 持锁，不能再次累加它们的未读。
		var matched []string
		if err := tx.Model(&basicModel.Chat{}).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("session_id = ? AND id IN ?", message.SessionID, keys).Pluck("user_id", &matched).Error; err != nil {
			return err
		}
		present := make(map[string]bool, len(matched))
		for _, id := range matched {
			present[id] = true
		}
		var missing []ChatRecipient
		for _, r := range recipients {
			if !present[r.UserID] {
				missing = append(missing, r)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		return applyWithLockedChats(tx, message, missing)
	}
	return applyWithLockedChats(tx, message, recipients)
}

func applyWithLockedChats(tx *gorm.DB, message *basicModel.Message, recipients []ChatRecipient) error {
	var existing []string
	if err := tx.Model(&basicModel.Chat{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("session_id = ?", message.SessionID).Pluck("user_id", &existing).Error; err != nil {
		return err
	}
	known := make(map[string]bool, len(existing))
	for _, id := range existing {
		known[id] = true
	}
	var create []basicModel.Chat
	var refresh []ChatRecipient
	for _, target := range recipients {
		if !known[target.UserID] {
			chat := basicModel.Chat{ID: utils.GenerateSfIDString(), UserID: target.UserID, PeerID: target.PeerID,
				SessionID: message.SessionID, SceneType: message.SceneType, LastMsgID: message.ID, LastMsgContent: message}
			if !target.Active {
				chat.UnreadNum = target.Incoming
				chat.UnreadMentionID = target.MentionID
			}
			create = append(create, chat)
			continue
		}
		refresh = append(refresh, target)
	}
	if len(create) > 0 {
		if err := tx.CreateInBatches(&create, 100).Error; err != nil {
			return err
		}
	}
	if len(refresh) == 0 {
		return nil
	}
	_, err := updatePreviews(tx, message, refresh, nil)
	return err
}

func updatePreviews(tx *gorm.DB, message *basicModel.Message, refresh []ChatRecipient, keys []string) (int64, error) {
	var changed int64
	content, err := json.Marshal(message)
	if err != nil {
		return 0, err
	}
	// 一次更新预览和未读，避免同一批会话写两遍。旧消息仍须计入未读。
	// MySQL 单表 UPDATE 从左到右求值，last_msg_id 必须放在依赖旧 ID 的列之后。
	const newer = "(last_msg_id IS NULL OR LENGTH(last_msg_id) < ? OR (LENGTH(last_msg_id) = ? AND last_msg_id < ?))"
	preview := func(column string, value any) clause.Assignment {
		return clause.Assignment{Column: clause.Column{Name: column}, Value: gorm.Expr(
			"CASE WHEN "+newer+" THEN ? ELSE ? END", len(message.ID), len(message.ID), message.ID, value, clause.Column{Name: column})}
	}
	for targets := range slices.Chunk(refresh, 500) {
		ids, unread := unreadIncrement(targets)
		var clear []string
		for _, target := range targets {
			if target.Active && target.Incoming > 0 {
				clear = append(clear, target.UserID)
			}
		}
		if len(clear) > 0 {
			unread = gorm.Expr("CASE WHEN user_id IN ? THEN 0 ELSE ? END", clear, unread)
		}
		set := clause.Set{
			{Column: clause.Column{Name: "unread_num"}, Value: unread},
			preview("last_msg_content", string(content)),
			preview("updated_at", localtime.Now()),
			preview("last_msg_id", message.ID),
		}
		// 提醒和未读数写在同一条 UPDATE 中。普通消息只更新预览，不覆盖未读提醒。
		var cases strings.Builder
		var args []any
		for _, target := range targets {
			mentionID := target.MentionID
			if target.Active && target.Incoming > 0 {
				mentionID = ""
			} else if mentionID == "" {
				continue
			}
			cases.WriteString(" WHEN ? THEN ?")
			args = append(args, target.UserID, mentionID)
		}
		if len(args) > 0 {
			set = append(set, clause.Assignment{Column: clause.Column{Name: "unread_mention_id"},
				Value: gorm.Expr("CASE user_id"+cases.String()+" ELSE unread_mention_id END", args...)})
		}
		query := tx.Model(&basicModel.Chat{}).Where("session_id = ? AND user_id IN ?", message.SessionID, ids)
		if len(keys) > 0 {
			query = query.Where("id IN ?", keys)
		}
		result := query.Clauses(set).UpdateColumns(map[string]any{})
		if result.Error != nil {
			return 0, result.Error
		}
		changed += result.RowsAffected
	}
	return changed, nil
}

func (d *chatDao) SetIsTopByIdAndUserId(db *gorm.DB, isTop bool, userId string, chatId string) error {
	chat, err := d.GetChatByIdAndUserId(db, userId, chatId)
	if err != nil {
		return err
	}
	if chat == nil {
		return errors.New("param.error")
	}
	if err = ContactsDao.SetIsTopByUserAndPeerId(db, isTop, userId, chat.PeerID); err != nil {
		return err
	}
	return d.touchUpdatedAtByIdAndUserId(db, userId, chatId)
}

func (d *chatDao) SetIsMuteByIdAndUserId(db *gorm.DB, isMute bool, userId string, chatId string) error {
	chat, err := d.GetChatByIdAndUserId(db, userId, chatId)
	if err != nil {
		return err
	}
	if chat == nil {
		return errors.New("param.error")
	}
	if err = ContactsDao.SetIsMuteByUserAndPeerId(db, isMute, userId, chat.PeerID); err != nil {
		return err
	}
	return d.touchUpdatedAtByIdAndUserId(db, userId, chatId)
}

func (d *chatDao) touchUpdatedAtByIdAndUserId(db *gorm.DB, userId string, chatId string) error {
	return db.Model(&basicModel.Chat{}).
		Where("id = ? AND user_id = ?", chatId, userId).
		Updates(map[string]interface{}{
			"updated_at": localtime.Now(),
		}).Error
}

func (d *chatDao) DeleteByIdAndUserId(db *gorm.DB, userId string, chatId string) (bool, error) {
	result := db.Unscoped().Where("user_id = ? AND id = ?", userId, chatId).Delete(&basicModel.Chat{})
	return result.RowsAffected > 0, result.Error
}

func unreadAfter(db *gorm.DB, userId, lastReadId string) *gorm.DB {
	query := db.Model(&basicModel.Message{}).Select("COUNT(*)").
		Where("session_id = t_chat.session_id AND from_id <> ?", userId)
	return afterMessageID(query, lastReadId)
}

// 旧回执只清除已看到的提醒，不能清掉在请求途中才到的另一条提醒。
func readColumns(count any, through string) map[string]any {
	var mention any = ""
	if through != "" {
		mention = gorm.Expr(`CASE WHEN LENGTH(unread_mention_id) < ? OR
			(LENGTH(unread_mention_id) = ? AND unread_mention_id <= ?)
			THEN '' ELSE unread_mention_id END`, len(through), len(through), through)
	}
	return map[string]any{"unread_num": count, "unread_mention_id": mention}
}

// TryMarkRead 在同一非锁定快照内读出会话和剩余条数。只有被确认的
// 会话仍处于该状态才更新。单条 UPDATE 自动提交，不跨客户端往返持锁。
func (d *chatDao) TryMarkRead(db *gorm.DB, userId, chatId, lastReadId string) (done, changed bool, err error) {
	chat := db.Session(&gorm.Session{SkipDefaultTransaction: true}).Model(&basicModel.Chat{}).
		Where("id = ? AND user_id = ? AND unread_num > 0", chatId, userId)
	if lastReadId == "" {
		update := chat.UpdateColumns(readColumns(0, ""))
		return true, update.RowsAffected > 0, update.Error
	}
	var snapshot struct {
		SessionID string
		LastMsgID string
		UnreadNum int
		Remaining int
	}
	read := chat.Session(&gorm.Session{}).
		Select("session_id, last_msg_id, unread_num, (?) AS remaining", unreadAfter(db, userId, lastReadId)).
		Limit(1).Find(&snapshot)
	if read.Error != nil || read.RowsAffected == 0 || snapshot.Remaining >= snapshot.UnreadNum {
		return true, false, read.Error
	}
	update := chat.Where("session_id = ? AND COALESCE(last_msg_id, '') = ? AND unread_num = ?",
		snapshot.SessionID, snapshot.LastMsgID, snapshot.UnreadNum).
		UpdateColumns(readColumns(snapshot.Remaining, lastReadId))
	return update.RowsAffected > 0, update.RowsAffected > 0, update.Error
}

func (d *chatDao) ClearUnreadByIdAndUserId(db *gorm.DB, userId, chatId, lastReadId string) error {
	_, err := d.AdvanceRead(db, userId, chatId, lastReadId)
	return err
}

func (d *chatDao) AdvanceRead(db *gorm.DB, userId, chatId, lastReadId string) (bool, error) {
	chat := db.Model(&basicModel.Chat{}).Where("id = ? AND user_id = ? AND unread_num > 0", chatId, userId)
	columns := readColumns(0, "")
	if lastReadId != "" {
		// SQLite 对值相同的更新也返回命中行数。旧回执不应产生跨端回声。
		remaining := unreadAfter(db, userId, lastReadId)
		chat = chat.Where("unread_num > (?)", remaining)
		columns = readColumns(gorm.Expr("(?)", remaining), lastReadId)
	}
	update := chat.UpdateColumns(columns)
	return update.RowsAffected > 0, update.Error
}

func (d *chatDao) UnscopedDeleteByGroupId(db *gorm.DB, groupId string) error {
	return db.Unscoped().Where("peer_id = ? AND scene_type = ?", groupId, constant.SceneType.Group).Delete(&basicModel.Chat{}).Error
}

func (d *chatDao) DeletePrivateChat(db *gorm.DB, userId, peerId string) error {
	return db.Unscoped().Where("user_id = ? AND peer_id = ?", userId, peerId).
		Where("(scene_type = ? OR scene_type = '' OR scene_type IS NULL)", constant.SceneType.User).
		Delete(&basicModel.Chat{}).Error
}

func (d *chatDao) DeleteGroupChat(db *gorm.DB, userId, groupId string) error {
	return db.Unscoped().Where("user_id = ? AND peer_id = ? AND scene_type = ?", userId, groupId, constant.SceneType.Group).
		Delete(&basicModel.Chat{}).Error
}
