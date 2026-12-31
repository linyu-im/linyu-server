package param

import (
	"encoding/json"

	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
)

type MessageMention struct {
	Id          string `json:"id"`
	MentionType string `json:"mentionType"`
}

type SendMessageToUserParam struct {
	SessionId   string           `json:"sessionId" binding:"required"`
	ClientMsgId string           `json:"clientMsgId" binding:"omitempty,max=128"`
	MsgType     string           `json:"msgType" binding:"required"`
	Content     json.RawMessage  `json:"content" binding:"required"`
	IsShowTime  bool             `json:"isShowTime"`
	QuoteMsgId  string           `json:"quoteMsgId"`
	Mentions    []MessageMention `json:"mentions"`
}

type SendMessageToGroupParam struct {
	ToGroupId string          `json:"toGroupId" binding:"required"`
	MsgType   string          `json:"msgType" binding:"required"`
	Content   json.RawMessage `json:"content" binding:"required"`
	Mentions  []struct {
		Id          string `json:"id"`
		MentionType string `json:"type"`
	} `json:"mentions"`
}

type MessagePageParam struct {
	ToId     string `json:"toId" binding:"required"`
	Page     int    `json:"page"`
	PageSize int    `json:"pageSize"`
}

type MessageListParam struct {
	RecoveryKey string `json:"recoveryKey,omitempty" binding:"omitempty,max=128"`
	SessionId   string `json:"sessionId" binding:"required"`
	ClientMsgId string `json:"clientMsgId" binding:"omitempty,max=128"`
	SinceMsgId  string `json:"sinceMsgId"`
	Limit       int    `json:"limit" binding:"omitempty,min=1,max=1000"`
}

type UploadMsgFileInfoParam struct {
	FileHash   string `json:"fileHash" binding:"required"`
	FileSize   int64  `json:"fileSize" binding:"required"`
	FileName   string `json:"fileName" binding:"required"`
	TotalChunk int    `json:"totalChunk" binding:"required"`
}

type ForwardMessageParam struct {
	ToPeerInfo []struct {
		PeerId        string `json:"peerId"`
		PeerSceneType string `json:"peerSceneType"`
	} `json:"toPeerInfo" binding:"required"`
	Message model.Message `json:"message" binding:"required"`
}
