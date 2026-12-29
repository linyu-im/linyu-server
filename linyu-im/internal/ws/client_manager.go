package ws

import (
	"fmt"
	"hash/maphash"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RussellLuo/timingwheel"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/logger"
	"go.uber.org/zap"
)

var Manager = NewClientManager()
var userLockSeed = maphash.MakeSeed()

type ClientManager struct {
	Users map[string]map[string]*Client
	lock  sync.RWMutex
	// 同一用户的连接替换与在线缓存更新按序执行，不在设备表锁内访问 Redis。
	userLocks     [64]sync.Mutex
	RetryMessages sync.Map
	Tw            *timingwheel.TimingWheel
}

func NewClientManager() *ClientManager {
	tw := timingwheel.NewTimingWheel(time.Second, 60)
	tw.Start()
	m := &ClientManager{
		Tw:    tw,
		Users: make(map[string]map[string]*Client),
	}
	InitTask(m)
	return m
}

func (m *ClientManager) userLock(userId string) *sync.Mutex {
	return &m.userLocks[maphash.String(userLockSeed, userId)%uint64(len(m.userLocks))]
}

func (m *ClientManager) Join(userId string, client *Client) bool {
	mu := m.userLock(userId)
	mu.Lock()
	defer mu.Unlock()

	old := m.clientForDevice(userId, client.Device)
	if old == client {
		return false
	}
	// 已经超时的握手可能从代理晚到，拒绝它时不能影响新连接或活跃会话。
	if old != nil && old.instance != "" && old.instance == client.instance && client.attempt <= old.attempt {
		client.stop()
		return false
	}
	// 在线缓存重新生效前，不能把旧窗口上报的活跃会话带到新连接。
	clearActiveSessions(userId, client.Device)
	m.lock.Lock()
	if m.Users[userId] == nil {
		m.Users[userId] = make(map[string]*Client)
	}
	m.Users[userId][client.Device] = client
	m.lock.Unlock()

	if old != nil {
		old.stop()
	}
	if err := db.CacheDB.SAdd(m.onlineDevicesKey(userId), 0, client.Device); err != nil {
		logger.Log.Error("failed to cache online device", zap.String("userId", userId), zap.String("device", client.Device), zap.Error(err))
	}
	return true
}

func (m *ClientManager) Leave(client *Client) {
	m.leave(client, 0)
}

func (m *ClientManager) leave(client *Client, expireBefore uint64) {
	userId, device := client.UserId, client.Device
	mu := m.userLock(userId)
	mu.Lock()
	defer mu.Unlock()

	m.lock.Lock()
	devices := m.Users[userId]
	// 被替换的写循环可能很晚才退出，过期候选也可能已经收到新心跳。
	if devices[device] != client || (expireBefore != 0 && atomic.LoadUint64(&client.HeartbeatTime) >= expireBefore) {
		m.lock.Unlock()
		return
	}
	delete(devices, device)
	if len(devices) == 0 {
		delete(m.Users, userId)
	}
	m.lock.Unlock()
	client.stop()
	clearActiveSessions(userId, device)
	if err := db.CacheDB.SRem(m.onlineDevicesKey(userId), device); err != nil {
		logger.Log.Error("failed to remove cached online device", zap.String("userId", userId), zap.String("device", device), zap.Error(err))
	}
}

func clearActiveSessions(userId, device string) {
	if err := db.CacheDB.Del(fmt.Sprintf(constant.RedisKey.UserActiveSession, userId, device)); err != nil {
		logger.Log.Error("failed to clear active sessions", zap.String("userId", userId), zap.String("device", device), zap.Error(err))
	}
}

func (m *ClientManager) onlineDevicesKey(userId string) string {
	return fmt.Sprintf(constant.RedisKey.UserOnline, userId)
}

func (m *ClientManager) SendToUsers(seqId string, userIds []string, data any) {
	// 同一推送的设备类型相同时响应内容完全一致，首发和重试共用不可变的帧。
	frames := make(map[string][]byte)
	for _, userId := range userIds {
		for _, client := range m.clientsForUser(userId) {
			frame, ok := frames[client.Device]
			if !ok {
				frame = SucceedResponse(seqId, client.Device, "server", data)
				frames[client.Device] = frame
			}
			key := retryKey{UserId: userId, Device: client.Device, SeqId: seqId}
			retry := &RetryMessage{retryKey: key, Frame: frame, origin: client.done}
			// 先登记再投递，防止快速 ACK 之后又生成一条重试任务。
			current, loaded := m.RetryMessages.LoadOrStore(key, retry)
			current.(*RetryMessage).push(client)
			if !loaded {
				m.scheduleRetry(retry, RetryIntervals)
			}
		}
	}
}

func (m *ClientManager) SendToUser(seqId string, userId string, data any) {
	m.SendToUsers(seqId, []string{userId}, data)
}

func (m *ClientManager) clientsForUser(userId string) []*Client {
	m.lock.RLock()
	clients := make([]*Client, 0, len(m.Users[userId]))
	for _, client := range m.Users[userId] {
		clients = append(clients, client)
	}
	m.lock.RUnlock()
	return clients
}

func (m *ClientManager) scheduleRetry(msg *RetryMessage, remaining []time.Duration) {
	key := msg.retryKey
	if len(remaining) == 0 {
		// 只有同一条消息从未入队才断开原连接，交给客户端重连补拉。
		// 最后一次入队仍可能正在等待 ACK；连接已替换时也不能误断新连接。
		if m.RetryMessages.CompareAndDelete(key, msg) && !msg.enqueued.Load() {
			client := m.clientForDevice(msg.UserId, msg.Device)
			if client != nil && client.done == msg.origin {
				m.Leave(client)
			}
		}
		return
	}
	m.Tw.AfterFunc(remaining[0], func() {
		if current, ok := m.RetryMessages.Load(key); !ok || current != msg {
			return
		}
		if client := m.clientForDevice(msg.UserId, msg.Device); client != nil {
			msg.push(client)
		}
		m.scheduleRetry(msg, remaining[1:])
	})
}

func (m *ClientManager) clientForDevice(userId, device string) *Client {
	m.lock.RLock()
	defer m.lock.RUnlock()
	return m.Users[userId][device]
}

// CleanExpiredClients 心跳清理
func (m *ClientManager) CleanExpiredClients() bool {
	expireBefore := uint64(time.Now().Add(-10 * time.Minute).Unix())
	var expired []*Client
	m.lock.RLock()
	for _, devices := range m.Users {
		for _, client := range devices {
			if atomic.LoadUint64(&client.HeartbeatTime) < expireBefore {
				expired = append(expired, client)
			}
		}
	}
	m.lock.RUnlock()
	for _, client := range expired {
		m.leave(client, expireBefore)
	}
	return true
}
