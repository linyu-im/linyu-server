package ws

import (
	"strconv"
	"strings"
)

// 只复制已通过 HTTP 鉴权和会话校验的查询结果。窗口标识、握手序号和本页随机值
// 共同标识一次补拉。独立的回复不进入消息推送、离线通知和回执重试队列。
func (m *ClientManager) TryHistoryReply(userID, key string, page any) {
	if userID == "" || len(key) > 128 {
		return
	}
	parts := strings.Split(key, ":")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return
	}
	attempt, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil || attempt == 0 {
		return
	}
	for _, c := range m.clientsForUser(userID) {
		if c.instance != parts[0] || c.attempt != attempt {
			continue
		}
		// 大页或慢连接只走原 HTTP 通道，避免挤占实时推送。
		if len(c.send) >= cap(c.send)/2 {
			return
		}
		frame := SucceedResponse(key, c.Device, "history-reply", page)
		if len(frame) > 0 && len(frame) <= 256<<10 {
			c.tryPush(frame)
		}
		return
	}
}
