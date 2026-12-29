package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/route"
	_ "github.com/linyu-im/linyu-server/linyu-im/internal/subscriber"
	"github.com/linyu-im/linyu-server/linyu-im/internal/ws"
)

func init() {
	route.Register("GET", "/ws", WsGinApiHandler)
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

func TryHistoryReply(userID, key string, page any) {
	ws.Manager.TryHistoryReply(userID, key, page)
}

func WsGinApiHandler(c *gin.Context) {
	userId := c.GetString("userId")
	// 与登录校验和活跃会话保持同一设备标识，包括网关从 User-Agent 推断的设备。
	device := c.GetString("device")
	if device == "" {
		device = c.GetHeader("device")
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	client := ws.NewRequestClient(conn, userId, device, c.Request)
	if !ws.Manager.Join(userId, client) {
		return
	}
	go client.Read()
	go client.Write()
}
