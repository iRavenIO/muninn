package who

// The commits say which template a space has and which version of it; the header only repeats that as a hint, so that
// a look at the header alone says whether there is anything to do. The hint is written from the state, never ahead of
// it, and mended where it says something else.

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
)

// reasonUnreadable is the word for a space whose header, log or key does not read.
const reasonUnreadable = "unreadable"

// agrees says whether the hint says what the state does.
func agrees(h space.Header, st *domain.State) bool {
	if st.Template.ID == "" {
		return h.Template == nil
	}
	return h.Template != nil && h.Template.ID == st.Template.ID && h.Template.Version == st.Template.Version
}

// stateFor gives the state that the header is held against: what this copy holds where that agrees with the hint, at
// no cost, and else what the store says now.
func (g *Gate) stateFor(ctx context.Context, id space.ID, h space.Header) (*domain.State, error) {
	sp := g.Spaces.Space(id, h)
	if st := sp.Held(); st != nil && st.Head > 0 && agrees(h, st) {
		return st, nil
	}
	return sp.State(ctx)
}

func (g *Gate) mend(ctx context.Context, id space.ID, h space.Header, st *domain.State, failed *Failed) (space.Header, error) {
	if _, _, change, err := hinted(h, st, failed); err != nil || !change {
		return h, err
	}
	err := g.onHeader(ctx, id, func(ctx context.Context, now space.Header) (err error) {
		// Another copy wrote it since it was read: what the commits say now, and its mark, count.
		if !sameHint(h, now) {
			if st, err = g.Spaces.Space(id, now).State(ctx); err != nil {
				return err
			}
		}
		h = now
		to, mark, change, err := hinted(h, st, failed)
		if err != nil || !change {
			return err
		}
		h, err = g.writeHint(ctx, id, h, to, mark)
		return err
	})
	return h, err
}

// hinted gives what the header has to say, and whether it says something else.
func hinted(h space.Header, st *domain.State, failed *Failed) (want *space.Template, mark json.RawMessage, change bool, _ error) {
	if st.Template.ID != "" {
		want = &space.Template{ID: st.Template.ID, Version: st.Template.Version}
		var f Failed
		switch {
		case failed != nil:
			f = *failed
		case markedFailed(h) && h.Template != nil && h.Template.ID == want.ID:
			// One that reads again is not unreadable any more.
			if json.Unmarshal(h.MigrationFailed, &f) != nil || f.Reason == reasonUnreadable {
				f = Failed{}
			}
		}
		if f.Version > want.Version {
			b, err := json.Marshal(f)
			if err != nil {
				return nil, nil, false, err
			}
			mark = b
		}
	}
	same := agrees(h, st) && (bytes.Equal(mark, h.MigrationFailed) || mark == nil && !markedFailed(h))
	return want, mark, !same, nil
}

func sameHint(a, b space.Header) bool {
	return (a.Template == nil) == (b.Template == nil) && (a.Template == nil || *a.Template == *b.Template) &&
		bytes.Equal(a.MigrationFailed, b.MigrationFailed)
}

// onHeader runs f on the header as it is, under the lock of the space: of two copies that write it, neither undoes
// what the other wrote.
func (g *Gate) onHeader(ctx context.Context, id space.ID, f func(context.Context, space.Header) error) error {
	lock := g.Spaces.Lock
	if lock == nil {
		lock = (&space.CacheLock{Cache: g.Spaces.Cache, Clock: clock.System{}}).Take
	}
	held, err := lock(ctx, id.Owner())
	if err != nil {
		return err
	}
	defer held.Release()
	h, err := space.ReadHeader(held, g.Spaces.Objects, id)
	if err != nil {
		return err
	}
	return f(held, h)
}

func (g *Gate) writeHint(ctx context.Context, id space.ID, h space.Header, to *space.Template, mark json.RawMessage) (space.Header, error) {
	if err := g.Creator.WriteHint(ctx, id, to, mark); err != nil {
		return h, err
	}
	h.Template, h.MigrationFailed = to, mark
	// A space that was removed meanwhile does not come back by its header.
	if owner := id.Owner(); ids.Valid(owner, domain.UserPrefix) {
		if err := g.stillThere(ctx, owner); err != nil {
			return h, err
		}
	}
	return h, nil
}
