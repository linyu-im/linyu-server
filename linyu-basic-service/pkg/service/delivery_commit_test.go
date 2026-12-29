package service

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/linyu-im/linyu-server/linyu-basic-service/pkg/model"
	"gorm.io/gorm"
)

type unknownCommit struct {
	gorm.Tx
	lost error
}

func (tx unknownCommit) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	// 实际提交已完成，模拟驱动收不到提交结果。
	time.Sleep(5 * time.Millisecond)
	return tx.lost
}

func TestMySQLDeliveryUnknownCommitDoesNotSplitBatch(t *testing.T) {
	d, item := newBatchTest(t)
	lost := errors.New("lost commit reply")
	attempts := 0
	var elapsed *time.Duration
	requireDelivery(t, d.Callback().Create().Before("gorm:create").Register("test:commit_reply", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_message" {
			attempts++
			wrapped, ok := tx.Statement.ConnPool.(*deliveryTx)
			if !ok {
				t.Fatal("transaction was not instrumented")
			}
			wrapped.Tx = unknownCommit{Tx: wrapped.Tx, lost: lost}
			elapsed = wrapped.commitTime
		}
	}))
	a, b := item("a", "x"), item("b", "y")
	writeDeliveries([]*delivery{a, b})
	if attempts != 1 || elapsed == nil || *elapsed < 5*time.Millisecond {
		t.Fatal("missing commit interval or unexpected retry")
	}
	for _, d := range []*delivery{a, b} {
		if !errors.Is(d.err, lost) || d.result != nil || d.message.ID != "" {
			t.Fatal("returned success before confirmation")
		}
	}
	var count int64
	requireDelivery(t, d.Model(&model.Message{}).Count(&count).Error)
	if count != 2 {
		t.Fatalf("unexpected rows after lost commit reply: %d", count)
	}
}

func TestMySQLDeliverySingleRead(t *testing.T) {
	d, item := newBatchTest(t)
	reads := 0
	requireDelivery(t, d.Callback().Query().Before("gorm:query").Register("test:delivery_reads", func(tx *gorm.DB) {
		if tx.Statement.Table == "t_message" {
			reads++
		}
	}))
	first := item("a", "first")
	writeDeliveries([]*delivery{first})
	requireDelivery(t, first.err)
	if reads != 1 {
		t.Fatalf("first send required %d message reads", reads)
	}
	same, next := item("a", "first"), item("b", "second")
	writeDeliveries([]*delivery{same, next})
	requireDelivery(t, same.err)
	requireDelivery(t, next.err)
	if reads != 2 || same.result.ID != first.result.ID || !bytes.Equal(first.result.Content, same.result.Content) || next.result.ID <= first.result.ID {
		t.Fatalf("mixed retry read count %d, incorrect ordering or replay", reads)
	}
}
