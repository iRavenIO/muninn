package app

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	ackWait     = 60 * time.Second
	giveUpAfter = 24 * time.Hour
)

// listener reads the stream of events as queue.Conn.Consume does, with one difference: a message of another
// installation is left in the queue and not ended. Installations are kept apart by their accounts, so there is none
// unless ODIN_QUEUE_URL is wrong; then two installations share the consumers, and to end the message would take it from
// the one it is for.
type listener struct {
	nc     *nats.Conn
	js     jetstream.JetStream
	tenant string
	out    queue.Publisher
	clock  clock.Clock
	told   atomic.Bool // that there are messages of another installation
}

func openListener(url, tenant string, out queue.Publisher) (*listener, error) {
	unavailable := errors.New("the queue cannot be reached")
	nc, err := nats.Connect(url, nats.MaxReconnects(-1), nats.ReconnectWait(time.Second), nats.Timeout(2*time.Second),
		nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {
			logx.Event(context.Background(), "queue.error", logx.ErrorKind("queue"))
		}))
	if err != nil {
		return nil, unavailable // the library's error can hold the address
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, unavailable
	}
	return &listener{nc: nc, js: js, tenant: tenant, out: out, clock: clock.System{}}, nil
}

// consume gives the messages of one subject to h until ctx ends.
func (l *listener) consume(ctx context.Context, consumer, subject string, h func(context.Context, queue.Message) error) error {
	cons, err := l.js.CreateOrUpdateConsumer(ctx, "EVENTS", jetstream.ConsumerConfig{Durable: consumer, FilterSubjects: []string{subject},
		// What is left for another installation is not acknowledged, and must not keep our own from coming.
		AckPolicy: jetstream.AckExplicitPolicy, AckWait: ackWait, MaxDeliver: -1, MaxAckPending: -1})
	if err != nil {
		return err
	}
	run, err := cons.Consume(func(m jetstream.Msg) { l.handle(ctx, m, h) })
	if err != nil {
		return err
	}
	<-ctx.Done()
	run.Stop()
	<-run.Closed()
	return ctx.Err()
}

func (l *listener) handle(ctx context.Context, m jetstream.Msg, h func(context.Context, queue.Message) error) {
	tries, age := uint64(1), time.Duration(0)
	if meta, err := m.Metadata(); err == nil {
		tries, age = meta.NumDelivered, l.clock.Now().Sub(meta.Timestamp)
	}
	var msg queue.Message
	err := json.Unmarshal(m.Data(), &msg)
	if err == nil && msg.Tenant != "" && msg.Tenant != l.tenant {
		if !l.told.Swap(true) {
			logx.Event(ctx, "queue.account_is_shared.check_ODIN_QUEUE_URL", logx.ErrorKind("other_installation"))
		}
		_ = m.NakWithDelay(retryWait(tries))
		return
	}
	if err != nil || msg.V != queue.Form || msg.Tenant == "" {
		// It will never become readable, for anybody.
		logx.Event(ctx, "queue.message_refused", logx.ErrorKind("envelope"))
		_ = m.Term()
		return
	}
	// A handler that works longer than the queue waits is not given the message twice.
	busy, stop := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(ackWait / 3)
		defer t.Stop()
		for {
			select {
			case <-busy.Done():
				return
			case <-t.C:
				_ = m.InProgress()
			}
		}
	}()
	err = guard(ctx, msg, h)
	stop()
	if err == nil {
		_ = m.Ack()
		return
	}
	if !giveUp(tries, age) {
		logx.Event(ctx, "queue.message_failed", logx.ID(msg.ID), logx.Attempt(int(tries)))
		_ = m.NakWithDelay(retryWait(tries))
		return
	}
	logx.Event(ctx, "queue.message_dropped", logx.ID(msg.ID), logx.Attempt(int(tries)))
	if err := l.out.Publish(ctx, "odin.muninn.alert.raised", queue.Actor{}, map[string]any{
		"key": "muninn.consumer.stuck", "severity": "warning", "data": map[string]any{"message": msg.ID}}); err != nil {
		logx.Event(ctx, "queue.alert_not_raised", logx.ErrorKind("queue"))
	}
	_ = m.Term()
}

// guard turns a panic of a handler into a failure, so that one message does not stop the service.
func guard(ctx context.Context, m queue.Message, h func(context.Context, queue.Message) error) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("the handler panicked")
		}
	}()
	return h(ctx, m)
}

// retryWait is how long a message waits after its n-th try.
func retryWait(n uint64) time.Duration {
	waits := []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 120 * time.Second}
	if n >= 1 && n <= uint64(len(waits)) {
		return waits[n-1]
	}
	return 10 * time.Minute
}

// giveUp tells whether a message was tried for a day. Neither its age nor the number of tries says so alone.
func giveUp(tries uint64, age time.Duration) bool {
	var waited time.Duration
	for n := uint64(1); n < tries && waited < giveUpAfter; n++ {
		waited += retryWait(n)
	}
	return waited >= giveUpAfter && age >= giveUpAfter
}
