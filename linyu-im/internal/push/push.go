// Package push delivers privacy-preserving APNs alerts independently of WS acknowledgements.
package push

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/event"
	"gorm.io/gorm/clause"
)

type Device struct {
	Token     string `gorm:"size:512;primaryKey"`
	UserID    string `gorm:"size:64;index;not null"`
	UpdatedAt time.Time
}

func (Device) TableName() string { return "t_im_push_device" }
func init()                      { db.AddMigrateTable(&Device{}) }

type provider struct {
	key                        *ecdsa.PrivateKey
	team, kid, topic, endpoint string
	client                     *http.Client
	bearer                     string
	renew                      time.Time
	queue                      chan alert
}
type alert struct {
	user, peer, body string
	sound            string
	expires          time.Time
}

// One worker serializes provider-token refresh and reuses the HTTP/2 connection.
var current = sync.OnceValue(func() *provider {
	path := os.Getenv("LINYU_APNS_KEY_FILE")
	if path == "" {
		return nil
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		log.Print("APNs: signing key unavailable")
		return nil
	}
	key, err := jwt.ParseECPrivateKeyFromPEM(pem)
	if err != nil || key.Params().BitSize != 256 {
		log.Print("APNs: invalid signing key")
		return nil
	}
	p := &provider{key: key, kid: os.Getenv("LINYU_APNS_KEY_ID"), team: os.Getenv("LINYU_APNS_TEAM_ID"), topic: os.Getenv("LINYU_APNS_TOPIC"), endpoint: "https://api.push.apple.com", client: &http.Client{Timeout: 5 * time.Second}, queue: make(chan alert, 512)}
	if p.team == "" || p.kid == "" || p.topic == "" {
		log.Print("APNs: missing team, key ID or topic")
		return nil
	}
	if os.Getenv("LINYU_APNS_SANDBOX") == "1" {
		p.endpoint = "https://api.sandbox.push.apple.com"
	}
	go func() {
		for a := range p.queue {
			p.deliver(a)
		}
	}()
	return p
})

func Update(user, token string, register bool) error {
	if !register {
		return db.RDB.Where("user_id = ? AND token = ?", user, token).Delete(&Device{}).Error
	}
	if current() == nil {
		return errors.New("APNs disabled")
	}
	return db.RDB.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "token"}}, DoUpdates: clause.AssignmentColumns([]string{"user_id", "updated_at"})}).Create(&Device{Token: token, UserID: user}).Error
}

func decode(e *event.WsDataEvent) (alert, bool) {
	var a alert
	if e == nil || e.Data == nil {
		return a, false
	}
	var m struct{ FromID, ToID, SceneType, Action, MsgType, Type, CallType string }
	b, err := json.Marshal(e.Data.Content)
	if err != nil || json.Unmarshal(b, &m) != nil {
		return a, false
	}
	a.peer = m.FromID
	a.sound = "linyu_message.wav"
	a.expires = time.Now().Add(time.Hour)
	switch e.Data.Type {
	case constant.WsDataType.Message:
		if m.SceneType == "group" {
			a.peer = m.ToID
		}
		a.body = "你收到了一条新消息"
	case constant.WsDataType.Call:
		if m.Action != "invite" {
			return a, false
		}
		a.body = "你收到了一条通话邀请"
		a.sound = "linyu_call.wav"
		if m.CallType == "video" {
			a.sound = "linyu_video.wav"
		}
		a.expires = time.Now().Add(40 * time.Second)
	case constant.WsDataType.Apply:
		a.peer = "requests"
		a.body = "收到新的好友申请"
		if m.Type == constant.ApplyType.Group {
			a.peer = "notices"
			a.body = "收到新的入群申请"
		}
	default:
		return a, false
	}
	return a, a.peer != ""
}

func Enqueue(e *event.WsDataEvent) {
	p := current()
	if p == nil {
		return
	}
	a, ok := decode(e)
	if !ok {
		return
	}
	for _, user := range e.ToUserIds {
		if user == "" || user == e.FromUserId {
			continue
		}
		a.user = user
		select {
		case p.queue <- a:
		default:
			log.Print("APNs: queue full")
			return
		}
	}
}
func (p *provider) deliver(a alert) {
	if time.Now().After(a.expires) {
		return
	}
	var devices []Device
	if db.RDB.Where("user_id = ?", a.user).Find(&devices).Error != nil || len(devices) == 0 {
		return
	}
	var muted int64
	if db.RDB.Table("t_contacts").Where("user_id = ? AND peer_id = ? AND is_mute = ?", a.user, a.peer, true).Count(&muted).Error != nil || muted > 0 {
		return
	}
	for _, d := range devices {
		invalid, err := p.send(d.Token, a)
		if invalid {
			db.RDB.Where("token = ? AND user_id = ? AND updated_at = ?", d.Token, d.UserID, d.UpdatedAt).Delete(&Device{})
		}
		if err != nil {
			log.Print("APNs: delivery failed")
		}
	}
}
func (p *provider) send(device string, a alert) (bool, error) {
	now := time.Now()
	if now.After(p.renew) {
		token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"iss": p.team, "iat": now.Unix()})
		token.Header["kid"] = p.kid
		bearer, err := token.SignedString(p.key)
		if err != nil {
			return false, err
		}
		p.bearer = bearer
		p.renew = now.Add(45 * time.Minute)
	}
	data, err := json.Marshal(map[string]any{
		"aps":  map[string]any{"alert": map[string]string{"title": "林语", "body": a.body}, "sound": a.sound},
		"peer": a.peer, "recipient": fmt.Sprintf("%x", sha256.Sum256([]byte(a.user))),
	})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequest(http.MethodPost, p.endpoint+"/3/device/"+device, bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	req.Header.Set("authorization", "bearer "+p.bearer)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("apns-topic", p.topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-expiration", strconv.FormatInt(a.expires.Unix(), 10))
	resp, err := p.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusGone {
		return true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("APNs returned %d", resp.StatusCode)
	}
	return false, nil
}
