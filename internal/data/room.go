package data

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/template"
	"github.com/iRavenIO/odin/pkg/errs"
)

const (
	// atOnce is how many statements of one caller may wait or run in this copy.
	atOnce = 4
	// patience is how long a statement waits for memory before the caller is told that there is none.
	patience = 10 * time.Second
)

// room shares out memory in the order it was asked for. A caller that holds nothing gets what it asks for if it is
// there. A caller that holds something gets more only while all callers together then hold at most half: so the other
// half goes to callers one statement each, and what is held is never more than half and one statement for each caller.
type room struct {
	patience time.Duration // 0 means patience

	mu      sync.Mutex
	held    int64
	queue   []*waiter
	callers map[string]*share
}

// share is what one caller has.
type share struct {
	statements int
	held       int64
	version    bool // of the tables of a version, which takes more for each step
}

type waiter struct {
	of    *share
	need  int64
	total int64
	ready chan struct{}
}

// errNeverFits is what needs more than the container can give to one request: waiting does not help.
func errNeverFits() error {
	return errs.New("store_unavailable", map[string]any{"reason": "never_fits"})
}

func busy() error { return errs.New("store_unavailable", map[string]any{"reason": "busy"}) }

// place is one statement of a caller, and the memory it has.
type place struct {
	r      *room
	caller string
	of     *share
	size   int64
	ended  bool
	body   *place // where its body is counted, once it has one
	held   bool   // end does nothing: who counted the body before the handler ends it after it
}

// enter lets one more statement of the caller in, without memory yet.
func (r *room) enter(caller string) (*place, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	of := r.callers[caller]
	if of == nil {
		of = &share{}
	}
	if of.statements >= atOnce {
		return nil, errs.New("rate_limited", map[string]any{"retry_after": 1, "max": atOnce})
	}
	if r.callers == nil {
		r.callers = map[string]*share{}
	}
	r.callers[caller] = of
	of.statements++
	return &place{r: r, caller: caller, of: of}, nil
}

// take waits for size bytes of the total, once for each place. A statement that needs more than the total gets all of
// it, and so runs alone; one that needs more than most, which the container can give to one, is refused at once, as
// waiting does not help. A most of nil has no end.
func (p *place) take(ctx context.Context, size int64, total, most func() int64) error {
	if most != nil && size > most() {
		return errNeverFits()
	}
	r := p.r
	r.mu.Lock()
	all := total()
	w := &waiter{of: p.of, need: min(size, all), total: all, ready: make(chan struct{})}
	if p.of.version && p.of.held > 0 {
		if len(r.queue) > 0 && r.queue[0].of.version && r.queue[0].of.held > 0 {
			r.mu.Unlock()
			return busy()
		}
		// It holds what others may wait for, so it stands first. With what it holds it is never more than the total.
		w.need = max(0, min(size, all-p.of.held))
		r.queue = slices.Insert(r.queue, 0, w)
	} else {
		r.queue = append(r.queue, w)
	}
	r.next()
	r.mu.Unlock()

	wait := r.patience
	if wait == 0 {
		wait = patience
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var err error
	select {
	case <-w.ready:
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = busy()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if i := slices.Index(r.queue, w); i >= 0 {
		r.queue = slices.Delete(r.queue, i, i+1)
		r.next() // it may have stood before one that fits
		return err
	}
	p.size = w.need // also when it was given in the very moment of an error: end gives it back
	return err
}

// next lets in who stands first, as long as there is room. A caller that waits for a further statement is passed by.
// The lock is held.
func (r *room) next() {
	for i := 0; i < len(r.queue); {
		w := r.queue[i]
		// A version with files is let in up to the total, and holds back the later ones until then.
		if w.of.held > 0 && !w.of.version && r.held+w.need > w.total/2 {
			i++
			continue
		}
		if r.held > 0 && r.held+w.need > w.total {
			return
		}
		r.held += w.need
		w.of.held += w.need
		r.queue = slices.Delete(r.queue, i, i+1)
		close(w.ready)
	}
}

// Tables is the share of the tables of one version in the room of the statements.
func (h *Handlers) Tables() template.Share { return &tableShare{h: h} }

type tableShare struct {
	h *Handlers
	p *place // the room of the files; nil while nothing is taken
}

// Take waits for the room of the next step. What the files take stays taken while it waits, so it stands first and holds
// back who comes later. Where another version with files stands there, this one is told at once that it is busy: neither
// would let the other go on. A step that does not fit beside its files in what one request can have never will.
func (t *tableShare) Take(ctx context.Context, need, held int64) error {
	if need+held > t.h.bound() {
		return errNeverFits()
	}
	of := &share{statements: 1, version: true}
	if t.p != nil {
		of = t.p.of
	}
	p := &place{r: &t.h.room, of: of}
	if err := p.take(ctx, need, t.h.statementMemory, nil); err != nil {
		p.keep(0) // it may have been given in the very moment of the error
		if t.p == nil {
			p.end()
		}
		return err
	}
	if t.p == nil {
		t.p = p
		return nil
	}
	t.h.room.mu.Lock()
	defer t.h.room.mu.Unlock()
	t.p.size += p.size
	return nil
}

// Keep lowers what is taken.
func (t *tableShare) Keep(held int64) {
	switch {
	case t.p == nil:
	case held <= 0:
		t.p.end()
		t.p = nil
	default:
		t.p.keep(held)
	}
}

// keep gives back all but size bytes.
func (p *place) keep(size int64) {
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if size < p.size {
		p.r.held -= p.size - size
		p.of.held -= p.size - size
		p.size = size
		p.r.next()
	}
}

// end gives everything back. It may be called twice.
func (p *place) end() {
	if p.held {
		return
	}
	if p.body != nil {
		p.body.end() // first: who is let in after this finds a place for its body too
	}
	p.keep(0)
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if p.ended {
		return
	}
	p.ended = true
	if p.of.statements--; p.of.statements == 0 {
		delete(p.r.callers, p.caller)
	}
}

func (r *room) used() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held
}

func (r *room) waits() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queue)
}
