package service

import (
	"bytes"
	"encoding/json"

	"github.com/linyu-im/linyu-server/linyu-basic-service/internal/dao"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/param"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
)

// 只采信发送请求中的提醒，转发和普通文本不能通过 content 携带旧提醒。
// 使用本次投递的成员快照，避免按提醒人数额外查询数据库。
func textWithMentions(message *model.Message, requested []param.MessageMention, recipients []dao.ChatRecipient) (json.RawMessage, map[string]bool, error) {
	raw := message.Content
	if message.SceneType != constant.SceneType.Group {
		requested = nil
	}
	// 普通文本不重新编码。JSON 键名也可能带 Unicode 转义。
	if len(requested) == 0 && !bytes.Contains(raw, []byte("\"mentions\"")) && !bytes.Contains(raw, []byte("\\u")) {
		return raw, nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, err
	}
	if fields == nil {
		return raw, nil, nil
	}
	_, hadMentions := fields["mentions"]
	delete(fields, "mentions")
	var valid []param.MessageMention
	var targets map[string]bool
	if len(requested) > 0 {
		members := make(map[string]bool, len(recipients))
		for _, recipient := range recipients {
			if recipient.UserID != "" && recipient.UserID != message.FromID {
				members[recipient.UserID] = true
			}
		}
		for _, item := range requested {
			if item.MentionType == "user" && members[item.Id] {
				valid = append(valid, item)
				delete(members, item.Id)
			}
		}
	}
	if len(valid) > 0 {
		targets = make(map[string]bool, len(valid))
		for _, item := range valid {
			targets[item.Id] = true
		}
		encoded, err := json.Marshal(valid)
		if err != nil {
			return nil, nil, err
		}
		fields["mentions"] = encoded
	} else if !hadMentions {
		return raw, nil, nil
	}
	body, err := json.Marshal(fields)
	return body, targets, err
}
