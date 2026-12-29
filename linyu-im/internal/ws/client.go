package ws

import (
	"encoding/json"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/logger"
	"go.uber.org/zap"
)

type Client struct {
	HeartbeatTime uint64
	UserId        string
	IP            string
	Conn          *websocket.Conn
	send          chan []byte
	done          chan struct{}
	stopOnce      sync.Once
	Device        string
	instance      string
	attempt       uint64
	ConnectTime   uint64
}

// 序号只在同一客户端进程内有意义。未携带序号的客户端保持原来的替换行为。
func NewRequestClient(conn *websocket.Conn, userId, device string, req *http.Request) *Client {
	client := NewClient(conn, userId, device)
	query := req.URL.Query()
	instance := query.Get("instance")
	attempt, err := strconv.ParseUint(query.Get("attempt"), 10, 64)
	if err == nil && attempt > 0 && instance != "" && len(instance) <= 64 {
		client.instance, client.attempt = instance, attempt
	}
	return client
}

func NewClient(conn *websocket.Conn, userId string, device string) *Client {
	currentTime := uint64(time.Now().Unix())
	return &Client{
		UserId:        userId,
		Device:        device,
		IP:            conn.RemoteAddr().String(),
		Conn:          conn,
		send:          make(chan []byte, 100),
		done:          make(chan struct{}),
		HeartbeatTime: currentTime,
		ConnectTime:   currentTime,
	}
}

// send 存在多个并发发送方，结束连接只关闭 done。
func (c *Client) stop() {
	c.stopOnce.Do(func() {
		close(c.done)
		if c.Conn != nil {
			_ = c.Conn.Close()
		}
	})
}

func (c *Client) Read() {
	defer func() {
		if r := recover(); r != nil {
			logger.Log.Error("ws read error", zap.String("stack", string(debug.Stack())), zap.Any("r", r))
		}
	}()
	defer c.stop()
	for {
		_, message, err := c.Conn.ReadMessage()
		if err != nil {
			return
		}
		request := &Request{}
		if err := json.Unmarshal(message, request); err != nil {
			c.SendMsg(ErrorResponse("", "", "", "Data formatting error"))
			continue
		}
		ProcessData(c, request)
	}
}

func (c *Client) Write() {
	defer func() {
		if r := recover(); r != nil {
			logger.Log.Error("ws write error", zap.String("stack", string(debug.Stack())), zap.Any("r", r))
		}
	}()
	defer Manager.Leave(c)
	for {
		select {
		case <-c.done:
			return
		case message := <-c.send:
			if err := c.Conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
				return
			}
			if err := c.Conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}
		}
	}
}

func (c *Client) SendMsg(msg []byte) {
	select {
	case <-c.done:
	case c.send <- msg:
	}
}

// 已登记重试的推送遇到慢连接时交给下一轮重试，避免阻塞其他收件人。
func (c *Client) tryPush(frame []byte) bool {
	select {
	case <-c.done:
		return false
	case c.send <- frame:
		return true
	default:
		return false
	}
}
