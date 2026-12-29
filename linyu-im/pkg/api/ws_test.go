package api

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db/cache"
	"github.com/linyu-im/linyu-server/linyu-im/internal/ws"
)

type onlineCache struct {
	cache.Cache
	removed chan struct{}
}

func (c *onlineCache) SRem(key string, members ...interface{}) error {
	err := c.Cache.SRem(key, members...)
	close(c.removed)
	return err
}

func TestSocketUsesDeviceResolvedByGateway(t *testing.T) {
	previous := db.CacheDB
	local := &onlineCache{Cache: cache.NewOtterClient(), removed: make(chan struct{})}
	db.CacheDB = local
	defer func() { db.CacheDB = previous }()
	router := gin.New()
	router.GET("/ws", func(c *gin.Context) {
		c.Set("userId", "socket-test")
		c.Set("device", "web") // 网关通过 User-Agent 识别设备，无显式 device 头。
		WsGinApiHandler(c)
	})
	server := httptest.NewServer(router)
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		client.Close()
		select {
		case <-local.removed:
		case <-time.After(3 * time.Second):
			t.Error("connection cleanup timeout")
		}
	}()
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteJSON(ws.Request{Route: "heartbeat", SeqId: "ping"}); err != nil {
		t.Fatal(err)
	}
	var reply ws.Response
	if err := client.ReadJSON(&reply); err != nil || reply.Code != 200 {
		t.Fatalf("heartbeat: %v %+v", err, reply)
	}
	devices, err := local.SMembers(fmt.Sprintf(constant.RedisKey.UserOnline, "socket-test"))
	if err != nil || len(devices) != 1 || devices[0] != "web" {
		t.Errorf("online devices %#v, want web: %v", devices, err)
	}
}
