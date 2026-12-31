package api

import (
	"encoding/hex"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/response"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/route"
	"github.com/linyu-im/linyu-server/linyu-im/internal/push"
)

func init() {
	route.Register("POST", "/im/v1/push/register", pushHandler(true))
	route.Register("POST", "/im/v1/push/unregister", pushHandler(false))
}
func pushHandler(register bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var p struct {
			Token string `json:"token" binding:"required,min=32,max=512"`
		}
		user := c.GetString("userId")
		if user == "" || c.ShouldBindJSON(&p) != nil {
			response.Fail(c, "param.error")
			return
		}
		token := strings.ToLower(p.Token)
		if _, err := hex.DecodeString(token); err != nil {
			response.Fail(c, "param.error")
			return
		}
		if err := push.Update(user, token, register); err != nil {
			response.Fail(c, "设备通知不可用")
			return
		}
		response.Ok(c, true)
	}
}
