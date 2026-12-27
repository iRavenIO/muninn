package sqlbox

import (
	"context"
	"sync/atomic"
)

// counted is a context that ends when the statements under it have done their work.
type counted struct {
	context.Context
	end   context.CancelCauseFunc
	most  int64
	asked atomic.Int64
}

// Err is what the progress handler asks after each thousand instructions of SQLite.
func (c *counted) Err() error {
	if c.asked.Add(1) > c.most {
		c.end(errTime)
	}
	return c.Context.Err()
}

// Counted gives the statements of a connection that is opened with the context an amount of work, most thousands of
// SQLite's instructions, whatever the clock says: a loaded machine changes nothing. done says how much was asked for.
func Counted(ctx context.Context, most int64) (_ context.Context, done func() int64, stop func()) {
	inner, end := context.WithCancelCause(ctx)
	c := &counted{Context: inner, end: end, most: most}
	return c, c.asked.Load, func() { end(nil) }
}
