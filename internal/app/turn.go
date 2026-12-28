package app

import (
	"context"
	"time"

	"github.com/iRavenIO/muninn/internal/template"
	"github.com/iRavenIO/odin/pkg/errs"
)

// tableWait is how long a table of a template waits for the turn of `index`.
const tableWait = 5 * time.Second

// turn lets one of the works that take much memory run at a time. In a container the service `index` has one: its own
// looks, rebuilds and walks, and the tables that it makes from templates.
type turn chan struct{}

// take waits for the turn until ctx ends.
func (t turn) take(ctx context.Context) (func(), error) {
	select {
	case t <- struct{}{}:
		return func() { <-t }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// room is the Room of the tables of templates. A version has the turn from its first table until its files are gone.
// One waits for it at most patience: a space is made within a time of its own, and a wait that used it up would count
// against the template.
func (t turn) room(most func() int64, patience time.Duration) func() template.Share {
	return func() template.Share { return &tableTurn{turn: t, most: most, patience: patience} }
}

type tableTurn struct {
	turn     turn
	most     func() int64
	patience time.Duration
	leave    func() // nil while the turn is not held
}

// Take refuses a step that does not fit beside the files in most: waiting does not help.
func (v *tableTurn) Take(ctx context.Context, need, held int64) error {
	if need+held > v.most() {
		return errs.New("store_unavailable", map[string]any{"reason": "never_fits"})
	}
	if v.leave != nil {
		return nil
	}
	wait, stop := context.WithTimeout(ctx, v.patience)
	defer stop()
	leave, err := v.turn.take(wait)
	if err != nil {
		if ctx.Err() == nil {
			err = errs.New("store_unavailable", map[string]any{"reason": "busy"})
		}
		return err
	}
	v.leave = leave
	return nil
}

// Keep gives the turn back when no file is left.
func (v *tableTurn) Keep(held int64) {
	if held <= 0 && v.leave != nil {
		v.leave()
		v.leave = nil
	}
}
