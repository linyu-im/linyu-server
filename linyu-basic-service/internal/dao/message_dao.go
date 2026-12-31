package dao

import (
	"errors"
	"time"

	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var MessageDao = newMessageDao()

func newMessageDao() *messageDao {
	return &messageDao{}
}

type messageDao struct{}

// 同步游标使用消息 ID。先通过主键写入锁定会话，再取号并持锁至提交。
// 不能锁消息表的末尾区间，否则同时发送首条消息时会发生间隙锁死锁。
func (r messageDao) LockSession(tx *gorm.DB, sessionID string) error {
	lock := model.MessageSessionLock{SessionID: sessionID}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&lock).Error
}

func (r messageDao) FindByClientID(tx *gorm.DB, m *model.Message) (*model.Message, error) {
	var previous model.Message
	result := tx.Where("session_id = ? AND from_id = ? AND client_msg_id = ?", m.SessionID, m.FromID, m.ClientMsgId).
		Limit(1).Find(&previous)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	return &previous, nil
}

// DeliveryState 在持有会话锁之后使用。游标和幂等键分别走已有索引，
// 即使尚无重复记录，派生表也保留一行游标，省去持锁期间的第二次查询。
func (r messageDao) DeliveryState(tx *gorm.DB, sessionID string, keys [][]any) ([]*model.Message, string, error) {
	const query = `SELECT h.head_id, m.* FROM
   (SELECT (SELECT id FROM t_message WHERE session_id = ? AND deleted_at IS NULL ORDER BY id DESC LIMIT 1) AS head_id) h
   LEFT JOIN t_message m ON m.session_id = ? AND (m.from_id, m.client_msg_id) IN ? AND m.deleted_at IS NULL`
	var rows []struct {
		model.Message
		HeadID string
	}
	if err := tx.Model(&model.Message{}).Raw(query, sessionID, sessionID, keys).Find(&rows).Error; err != nil {
		return nil, "", err
	}
	if len(rows) == 0 {
		return nil, "", errors.New("missing delivery cursor")
	}
	var matches []*model.Message
	for i := range rows {
		if rows[i].ID != "" {
			matches = append(matches, &rows[i].Message)
		}
	}
	return matches, rows[0].HeadID, nil
}

func (r messageDao) NextID(tx *gorm.DB, sessionID string) (string, error) {
	var ids []string
	if err := tx.Model(&model.Message{}).
		Where("session_id = ?", sessionID).Order("id DESC").Limit(1).Pluck("id", &ids).Error; err != nil {
		return "", err
	}
	var head string
	if len(ids) != 0 {
		head = ids[0]
	}
	return r.NextIDAfter(head)
}

func (r messageDao) NextIDAfter(head string) (string, error) {
	// 不同节点在同一毫秒生成的 ID 可能逆序，允许等待下一毫秒。
	for attempt := 0; attempt < 3; attempt++ {
		id := utils.GenerateSfIDString()
		if len(id) > len(head) || (len(id) == len(head) && id > head) {
			return id, nil
		}
		time.Sleep(time.Millisecond)
	}
	return "", errors.New("message ID clock is behind the session cursor")
}

func (r messageDao) Create(db *gorm.DB, message *model.Message) error {
	if err := db.Create(message).Error; err != nil {
		return err
	}
	return nil
}

func (r messageDao) GetLatestMessagesBySessionID(db *gorm.DB, sessionID string, limit int) []*model.Message {
	var messages []*model.Message
	result := db.Where("session_id = ?", sessionID).Order("created_at DESC, id DESC").
		Limit(limit).Find(&messages)

	if result.Error != nil {
		return []*model.Message{}
	}

	return messages
}

// 雪花 ID 是十进制正 int64，存为字符串。常规 19 位游标仍按复合索引做范围查询。
const maxMessageIDDigits = 19

func afterMessageID(query *gorm.DB, cursor string) *gorm.DB {
	if len(cursor) == maxMessageIDDigits {
		return query.Where("id > ? AND LENGTH(id) = ?", cursor, maxMessageIDDigits)
	}
	return query.Where("(LENGTH(id) > ? OR (LENGTH(id) = ? AND id > ?))", len(cursor), len(cursor), cursor)
}

func (r messageDao) ListMessagesBySessionIDSinceMsgID(db *gorm.DB, sessionID string, sinceMsgId string, limit int) ([]*model.Message, error) {
	var messages []*model.Message
	query := db.Where("session_id = ?", sessionID)
	if sinceMsgId != "" {
		query = afterMessageID(query, sinceMsgId)
	}
	if limit > 0 {
		// 翻页顺序必须与游标比较一致，尤其是同一秒内发送的消息。
		if len(sinceMsgId) != maxMessageIDDigits {
			query = query.Order("LENGTH(id) ASC")
		}
		query = query.Order("id ASC").Limit(limit)
	} else {
		// 兼容旧端，省略 limit 时仍返回所有增量。
		query = query.Order("created_at ASC, id ASC")
	}
	if err := query.Find(&messages).Error; err != nil {
		return nil, err
	}
	return messages, nil
}

func (r messageDao) PageMessagesBySessionID(db *gorm.DB, sessionID string, page int, pageSize int) ([]*model.Message, int64, error) {

	var messages []*model.Message
	var total int64

	if page <= 0 {
		page = 1
	}

	if pageSize <= 0 {
		pageSize = 10
	}

	baseQuery := db.Model(&model.Message{}).
		Where("session_id = ?", sessionID)

	if err := baseQuery.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize

	if err := db.Model(&model.Message{}).
		Where("session_id = ?", sessionID).
		Order("created_at DESC, id DESC").
		Offset(offset).
		Limit(pageSize).
		Find(&messages).Error; err != nil {

		return nil, 0, err
	}

	return messages, total, nil
}
