package app

import (
	"context"
	"time"

	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	sweepSharedEvery = 30 * time.Second
	consumeAgain     = 5 * time.Second
)

// events gives the messages of one subject to f until ctx ends, whatever becomes of the queue. All copies of a service
// share the consumer, so each message comes to one of them.
func (p *program) events(ctx context.Context, consumer, subject string, f func(context.Context, queue.Message) error) {
	for ctx.Err() == nil {
		if err := p.listener.consume(ctx, consumer, subject, f); err != nil && ctx.Err() == nil {
			logx.Event(ctx, "muninn.events.not_taken", logx.ErrorKind("queue"))
		}
		select {
		case <-ctx.Done():
		case <-time.After(consumeAgain):
		}
	}
}

// sweepShared finishes and removes what a crash or a lost event left of a shared space, and goes on with the users who
// were deleted. It is safe in every copy at once.
func (p *program) sweepShared(ctx context.Context) {
	tick := time.NewTicker(sweepSharedEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := p.gates.SweepShared(ctx); err != nil && ctx.Err() == nil {
				logx.Event(ctx, "muninn.shared.not_swept", logx.ErrorKind("store"))
			}
			if err := p.gates.SweepDeleted(ctx); err != nil && ctx.Err() == nil {
				logx.Event(ctx, "muninn.users.not_swept", logx.ErrorKind("store"))
			}
		}
	}
}

// catchUpEvery is how long the index service waits between two looks for a template whose spaces are behind.
const catchUpEvery = 5 * time.Second

func (p *program) catchingUp(ctx context.Context) {
	tick := time.NewTicker(catchUpEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := p.catchUp(ctx); err != nil && ctx.Err() == nil {
				logx.Event(ctx, "muninn.template.not_caught_up", logx.ErrorKind("store"))
			}
		}
	}
}
