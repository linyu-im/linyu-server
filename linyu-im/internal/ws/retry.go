package ws

import (
	"sync/atomic"
	"time"
)

var RetryIntervals = []time.Duration{
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

type retryKey struct {
	UserId string
	Device string
	SeqId  string
}

type RetryMessage struct {
	retryKey
	Frame []byte
	// 仅保留首发连接的标识，不让计时器持有整个连接及其发送队列。
	origin   <-chan struct{}
	enqueued atomic.Bool
}

func (msg *RetryMessage) push(client *Client) {
	if client.tryPush(msg.Frame) {
		msg.enqueued.Store(true)
	}
}
