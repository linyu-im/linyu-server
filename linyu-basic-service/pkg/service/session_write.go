package service

import (
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	basicDao "github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	basicModel "github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
	"gorm.io/gorm"
)

// 同群突发时，限制占用连接的前置查询，等待者不持有数据库连接。
// 单进程内只有一个写入者。跨进程仍靠事务内的 LockSession 保证提交顺序。
var deliveryQueues = struct {
	sync.Mutex
	bySession map[string]*sessionWriter
}{bySession: make(map[string]*sessionWriter)}

type sessionWriter struct {
	membership sync.RWMutex
	refs       int
	slots      chan struct{}
	ready      chan *delivery
	writer     chan struct{}

	retryMu sync.Mutex
	retries map[[2]string]*retrySnapshot

	memberMu             sync.Mutex
	activeRead, nextRead *memberRead
}

type memberRead struct {
	done    chan struct{}
	ids     []string
	chatIDs map[string]string
	err     error
}

// 同一会话正在查询时，新请求只能加入尚未发起的下一轮。
// 不复用请求到达之前的权限快照，不等待凑批，也不持锁查询。
func (q *sessionWriter) deliveryMembers(groupID, sessionID string) ([]string, map[string]string, error) {
	if q == nil || cap(q.slots) == 1 {
		return basicDao.GroupMemberDao.DeliveryMembers(db.RDB, groupID, sessionID)
	}
	q.memberMu.Lock()
	if batch := q.nextRead; batch != nil {
		q.memberMu.Unlock()
		<-batch.done
		return batch.ids, batch.chatIDs, batch.err
	}
	batch := &memberRead{done: make(chan struct{})}
	prev := q.activeRead
	if prev == nil {
		q.activeRead = batch
	} else {
		q.nextRead = batch
	}
	q.memberMu.Unlock()
	if prev != nil {
		<-prev.done
	}
	defer func() {
		q.memberMu.Lock()
		q.activeRead, q.nextRead = q.nextRead, nil
		close(batch.done)
		q.memberMu.Unlock()
	}()
	batch.ids, batch.chatIDs, batch.err = basicDao.GroupMemberDao.DeliveryMembers(db.RDB, groupID, sessionID)
	return batch.ids, batch.chatIDs, batch.err
}

// 每次发送独占自己的预查名额，与会话队列的生命周期分开。
type sendPermit struct {
	*sessionWriter
	preparing bool
}

func acquireWriter(sessionID string) *sendPermit {
	deliveryQueues.Lock()
	q := deliveryQueues.bySession[sessionID]
	if q == nil {
		limit := 1
		if utils.GetSessionSceneType(sessionID) == constant.SceneType.Group && db.RDB.Dialector.Name() == "mysql" {
			limit = 16
		}
		q = &sessionWriter{slots: make(chan struct{}, limit), ready: make(chan *delivery, limit), writer: make(chan struct{}, 1)}
		deliveryQueues.bySession[sessionID] = q
	}
	q.refs++
	deliveryQueues.Unlock()
	q.slots <- struct{}{}
	return &sendPermit{sessionWriter: q, preparing: true}
}

func (q *sendPermit) release(sessionID string) {
	if q.preparing {
		<-q.slots
	}
	deliveryQueues.Lock()
	q.refs--
	if q.refs == 0 {
		delete(deliveryQueues.bySession, sessionID)
	}
	deliveryQueues.Unlock()
}

type delivery struct {
	mentionTargets map[string]bool
	userID         string
	message        *basicModel.Message
	recipients     []basicDao.ChatRecipient
	result         *basicModel.Message
	err            error
	done           chan struct{}
	tracked        bool
}

// 同一笔发送的重试共用一次通知。关闭 done 后，快照只读。
type retrySnapshot struct {
	done   chan struct{}
	result *basicModel.Message
	err    error
}

func cloneDeliveryResult(m *basicModel.Message) *basicModel.Message {
	if m == nil {
		return nil
	}
	result := *m
	result.Content = slices.Clone(m.Content)
	return &result
}

// 每次请求单独完成权限检查。只合并同会话、同发送人、同客户端消息号
// 的在途发送，正文以先入队的请求为准，与数据库的幂等判断一致。
func (q *sessionWriter) joinPending(item *delivery) *retrySnapshot {
	m := item.message
	if m.ID != "" || m.ClientMsgId == "" || m.FromID != item.userID {
		return nil
	}
	key := [2]string{m.FromID, m.ClientMsgId}
	q.retryMu.Lock()
	defer q.retryMu.Unlock()
	if q.retries == nil {
		q.retries = make(map[[2]string]*retrySnapshot)
	}
	if waiting, ok := q.retries[key]; ok {
		if waiting == nil {
			waiting = &retrySnapshot{done: make(chan struct{})}
			q.retries[key] = waiting
		}
		return waiting
	}
	q.retries[key] = nil
	item.tracked = true
	return nil
}

func (q *sessionWriter) finish(sent *delivery) {
	if sent.tracked {
		key := [2]string{sent.message.FromID, sent.message.ClientMsgId}
		q.retryMu.Lock()
		waiting := q.retries[key]
		delete(q.retries, key)
		q.retryMu.Unlock()
		// 放行原请求前只复制一次，写入者无需逐个处理重试。
		if waiting != nil {
			waiting.err = sent.err
			waiting.result = cloneDeliveryResult(sent.result)
			close(waiting.done)
		}
	}
	close(sent.done)
}

// 只取已经通过校验的请求，不等待凑批。按就绪顺序提交和发布。
func (q *sendPermit) submit(item *delivery) (*basicModel.Message, error) {
	if cap(q.slots) == 1 {
		// 私聊与 SQLite 从预查到提交始终独占唯一名额。
		writeDeliveries([]*delivery{item})
		return item.result, item.err
	}
	if waiting := q.joinPending(item); waiting != nil {
		<-q.slots
		q.preparing = false
		<-waiting.done
		return cloneDeliveryResult(waiting.result), waiting.err
	}
	item.done = make(chan struct{})
	q.ready <- item
	// 已进入有界队列才归还名额，允许上一批事务与下一批预查重叠。
	<-q.slots
	q.preparing = false
	select {
	case <-item.done:
		// 同批已提交的请求无需再排队获取写锁。
		return item.result, item.err
	case q.writer <- struct{}{}:
		defer func() { <-q.writer }()
	}
	// 完成通知与写入名额可能同时就绪，获得名额后再次检查。
	if item.result != nil || item.err != nil {
		return item.result, item.err
	}
	// len(ready) 不含已经完成预查、正在等待入队的发送者。只接收当下
	// 已就绪的请求，最多一份队列加一份预查名额，不等待凑批。
	batch := make([]*delivery, 0, cap(q.ready)+cap(q.slots))
drain:
	for len(batch) < cap(batch) {
		select {
		case next := <-q.ready:
			batch = append(batch, next)
		default:
			break drain
		}
	}
	for len(batch) > 0 {
		// 仅合并连续且快照一致的消息，避免单条特殊消息使整批退化成逐条事务。
		n := 1
		for n < len(batch) && canBatch([]*delivery{batch[0], batch[n]}) {
			n++
		}
		writeDeliveries(batch[:n])
		for _, sent := range batch[:n] {
			q.finish(sent)
		}
		batch = batch[n:]
	}
	return item.result, item.err
}

// 只计量数据库驱动的事务结束调用，仍由 GORM 决定提交、回滚和错误传播。
// 这里的提交时间包含服务端执行和网络往返，不能直接解释为磁盘落盘耗时。
type deliveryTx struct {
	gorm.Tx
	commitTime, rollbackTime *time.Duration
}

func (tx deliveryTx) Commit() error {
	started := time.Now()
	err := tx.Tx.Commit()
	*tx.commitTime += time.Since(started)
	return err
}

func (tx deliveryTx) Rollback() error {
	started := time.Now()
	err := tx.Tx.Rollback()
	*tx.rollbackTime += time.Since(started)
	return err
}

func writeDeliveries(batch []*delivery) {
	if len(batch) > 1 && !canBatch(batch) {
		for i := range batch {
			writeDeliveries(batch[i : i+1])
		}
		return
	}
	candidates := make([]basicModel.Message, len(batch))
	previous := make([]*basicModel.Message, len(batch))
	var writeFailed bool
	// 事务结束后才记录慢操作，区分等会话锁、消息写入、更新预览和提交。
	// 不输出会话标识、用户、SQL 或消息正文。
	started := time.Now()
	var lockTime, previewTime, bodyTime time.Duration
	var commitTime, rollbackTime time.Duration
	attempts := 0
	err := chatWrite(func(tx *gorm.DB) (err error) {
		attempts++
		if pool, ok := tx.Statement.ConnPool.(gorm.Tx); ok {
			tx.Statement.ConnPool = &deliveryTx{Tx: pool, commitTime: &commitTime, rollbackTime: &rollbackTime}
		}
		begin := time.Now()
		defer func() { bodyTime += time.Since(begin) }()
		writeFailed = false
		err = basicDao.MessageDao.LockSession(tx, batch[0].message.SessionID)
		lockTime += time.Since(begin)
		if err != nil {
			return err
		}
		if len(batch) > 1 {
			// 只在批量语句失败时拆批。死锁由 chatWrite 有限重试，
			// 会话锁失败或提交结果未知时不能再拆批重发。
			err = saveGroupBatch(tx, batch, candidates, previous, &previewTime)
			writeFailed = err != nil && !isMySQLDeadlock(err)
			return err
		}
		previous[0], err = saveDelivery(tx, batch[0], &candidates[0], &previewTime)
		return err
	})
	if total := time.Since(started); total >= 200*time.Millisecond {
		slog.Warn("消息写入事务耗时较长", "batch", len(batch), "total", total, "sessionLock", lockTime,
			"messages", bodyTime-lockTime-previewTime, "previews", previewTime, "commit", commitTime, "rollback", rollbackTime,
			"attempts", attempts, "transactionOverhead", total-bodyTime-commitTime-rollbackTime, "failed", err != nil)
	}
	if err != nil && writeFailed && len(batch) > 1 {
		// 事务回滚后逐条处理，避免单条异常影响其余发送。
		for i := range batch {
			writeDeliveries(batch[i : i+1])
		}
		return
	}
	for i, item := range batch {
		item.err = err
		if err != nil {
			continue
		}
		if previous[i] != nil {
			item.result = previous[i]
			continue
		}
		*item.message = candidates[i]
		item.result = item.message
		item.publish()
	}
}

// 每条消息保留自己的成员和活跃快照。仅收件人一致、无需自动清零时，
// 可以把最后的预览和每个人累计的未读一次性写入。
func canBatch(batch []*delivery) bool {
	base := batch[0].recipients
	for _, item := range batch {
		if item.message.ID != "" || len(item.recipients) != len(base) {
			return false
		}
		for i, r := range item.recipients {
			if r.Active || r.UserID != base[i].UserID || r.PeerID != base[i].PeerID {
				return false
			}
		}
	}
	return true
}

func saveGroupBatch(tx *gorm.DB, batch []*delivery, candidates []basicModel.Message, previous []*basicModel.Message, previewTime *time.Duration) error {
	session := batch[0].message.SessionID
	seen := make(map[[2]string]*basicModel.Message)
	var keys [][]any
	for _, item := range batch {
		m := item.message
		if m.ClientMsgId != "" {
			keys = append(keys, []any{m.FromID, m.ClientMsgId})
		}
	}
	var head string
	if len(keys) > 0 {
		var rows []*basicModel.Message
		var err error
		rows, head, err = basicDao.MessageDao.DeliveryState(tx, session, keys)
		if err != nil {
			return err
		}
		for _, m := range rows {
			seen[[2]string{m.FromID, m.ClientMsgId}] = m
		}
	}
	recipients := slices.Clone(batch[0].recipients)
	for i := range recipients {
		recipients[i].Incoming = 0
		recipients[i].MentionID = ""
	}
	var fresh []*basicModel.Message
	for i, item := range batch {
		m := item.message
		key := [2]string{m.FromID, m.ClientMsgId}
		previous[i] = seen[key]
		if previous[i] != nil {
			continue
		}
		next := &candidates[i]
		*next = *m
		if len(fresh) == 0 {
			var id string
			var err error
			if len(keys) > 0 {
				id, err = basicDao.MessageDao.NextIDAfter(head)
			} else {
				id, err = basicDao.MessageDao.NextID(tx, session)
			}
			if err != nil {
				return err
			}
			next.ID = id
		} else {
			next.ID = utils.GenerateSfIDString()
			prev := fresh[len(fresh)-1].ID
			if len(next.ID) < len(prev) || (len(next.ID) == len(prev) && next.ID <= prev) {
				return errors.New("non-increasing batch message ID")
			}
		}
		fresh = append(fresh, next)
		if m.ClientMsgId != "" {
			seen[key] = next
		}
		for j, r := range item.recipients {
			recipients[j].Incoming += r.Incoming
			// 批内只有新写入且确实提及该成员的消息才能推进提醒位置。
			if item.mentionTargets[r.UserID] {
				recipients[j].MentionID = next.ID
			}
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	if err := tx.Create(&fresh).Error; err != nil {
		return err
	}
	return applyPreviews(tx, fresh[len(fresh)-1], recipients, previewTime)
}

func applyPreviews(tx *gorm.DB, message *basicModel.Message, recipients []basicDao.ChatRecipient, elapsed *time.Duration) error {
	start := time.Now()
	err := basicDao.ChatDao.ApplyMessage(tx, message, recipients)
	*elapsed += time.Since(start)
	return err
}
