package api

import (
	"testing"
	"time"
)

func TestTurnConfig(t *testing.T) {
	now := time.Unix(100, 0)
	urls := "turn:relay.example.test:3478,turns:relay.example.test:5349,stun:unused"
	if turnConfig("17", urls, "", now) != nil {
		t.Fatal("missing shared secret")
	}
	servers := turnConfig("17", urls, "test-key", now)
	if len(servers) != 1 || len(servers[0].URLs) != 2 || servers[0].Username != "7300:17" || servers[0].Credential == "" {
		t.Fatal("invalid TURN config")
	}
}
