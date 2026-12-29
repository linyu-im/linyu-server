package service

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"
)

type heldCommit struct {
	gorm.Tx
	entered chan struct{}
	resume  chan struct{}
	err     error
}

func (tx heldCommit) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	close(tx.entered)
	<-tx.resume
	return tx.err
}

func TestGroupInFlightRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"confirmed", nil}, {"unknown", errors.New("lost commit reply")}} {
		t.Run(tc.name, func(t *testing.T) {
			d, item := newBatchTest(t)
			first, retry, later := item("a", "k"), item("a", "k"), item("a", "k")
			retry.message.Content = []byte(`{"text":"changed"}`)
			entered, resume := make(chan struct{}), make(chan struct{})
			defer func() {
				if resume != nil {
					close(resume)
				}
			}()
			requireDelivery(t, d.Callback().Create().Before("gorm:create").Register("test:hold", func(tx *gorm.DB) {
				if tx.Statement.Table == "t_message" {
					wrapped := tx.Statement.ConnPool.(*deliveryTx)
					wrapped.Tx = heldCommit{wrapped.Tx, entered, resume, tc.err}
				}
			}))
			const session = "group_g"
			leader, follower := acquireWriter(session), acquireWriter(session)
			defer leader.release(session)
			defer follower.release(session)
			run := func(p *sendPermit, x *delivery) <-chan *delivery {
				out := make(chan *delivery, 1)
				go func() {
					m, err := p.submit(x)
					out <- &delivery{result: m, err: err}
				}()
				return out
			}
			a := run(leader, first)
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("commit not reached")
			}
			b := run(follower, retry)
			other := acquireWriter(session)
			defer other.release(session)
			c := run(other, item("a", "k"))
			deadline := time.Now().Add(2 * time.Second)
			for len(leader.slots) != 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if len(leader.slots) != 0 || len(leader.ready) != 0 {
				t.Error("retry queued another transaction")
			}
			select {
			case <-b:
				t.Fatal("acknowledged before commit reply")
			case <-c:
				t.Fatal("another retry acknowledged before commit reply")
			default:
			}
			close(resume)
			resume = nil
			x, y, z := <-a, <-b, <-c
			if !errors.Is(x.err, tc.err) || !errors.Is(y.err, tc.err) || !errors.Is(z.err, tc.err) {
				t.Fatalf("errors: %v %v %v", x.err, y.err, z.err)
			}
			if tc.err != nil {
				if x.result != nil || y.result != nil || z.result != nil {
					t.Fatal("reported success after unknown commit")
				}
			} else {
				for _, result := range []*delivery{y, z} {
					if x.result == result.result || x.result.ID != result.result.ID || !bytes.Equal(x.result.Content, result.result.Content) {
						t.Fatal("mismatched result")
					}
				}
				y.result.Content[0] = '!'
				if x.result.Content[0] == '!' || z.result.Content[0] == '!' {
					t.Fatal("shared content")
				}
			}
			p := acquireWriter(session)
			defer p.release(session)
			got, err := p.submit(later)
			requireDelivery(t, err)
			if got == nil || got.ID == "" || len(p.retries) != 0 {
				t.Fatal("failed to reconcile after completion")
			}
		})
	}
}

func TestGroupRetryScope(t *testing.T) {
	_, item := newBatchTest(t)
	q := new(sessionWriter)
	for _, x := range []*delivery{item("a", "x"), item("b", "x"), item("a", ""), item("a", "")} {
		if q.joinPending(x) != nil {
			t.Fatal("unexpected retry scope")
		}
	}
	if len(q.retries) != 2 || q.retries[[2]string{"a", "x"}] != nil {
		t.Fatal("allocated a snapshot before any retry")
	}
	waiting := q.joinPending(item("a", "x"))
	if waiting == nil || waiting != q.joinPending(item("a", "x")) {
		t.Fatal("same-key retries must share one notification and snapshot")
	}
}
