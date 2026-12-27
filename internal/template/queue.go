package template

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
)

// queue lets one table be made at a time in this copy: each may take sqlbox.WriteNeed(0) of memory. The turn goes to
// the template that has had the least time, so the users of a slow one do not keep the users of another waiting; within
// a template it goes to the space that was begun first, so that one is finished before the next takes the time.
// The zero value is ready.
type queue struct {
	mu      sync.Mutex
	begun   uint64
	taken   bool
	of      string // whose turn it is
	waiting []*waiter
	had     map[string]time.Duration // the time of each template that waits or has the turn
	least   time.Duration            // what a template that comes new is taken to have had
}

type waiter struct {
	of    string
	age   uint64
	ready chan struct{}
}

// begin gives the age of a new making.
func (q *queue) begin() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.begun++
	return q.begun
}

// enter waits for the turn, at most patience. Who gets no error calls leave.
func (q *queue) enter(ctx context.Context, of string, age uint64, patience time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w := &waiter{of: of, age: age, ready: make(chan struct{})}
	q.mu.Lock()
	if q.had == nil {
		q.had = map[string]time.Duration{}
	}
	if !q.busyWith(of) {
		// It does not get the time it did not ask for: else it would now keep all others waiting.
		q.had[of] = max(q.had[of], q.least)
	}
	q.waiting = append(q.waiting, w)
	q.next()
	q.mu.Unlock()

	timer := time.NewTimer(patience)
	defer timer.Stop()
	var err error
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errs.New("store_unavailable", map[string]any{"reason": "busy"})
	}
	q.mu.Lock()
	i := slices.Index(q.waiting, w)
	if i >= 0 {
		q.waiting = slices.Delete(q.waiting, i, i+1)
	}
	q.mu.Unlock()
	if i < 0 {
		q.leave(0) // the turn came in this very moment
	}
	return err
}

// leave ends the turn, which took this long.
func (q *queue) leave(took time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.had[q.of] += took
	q.taken = false
	q.next()
}

func (q *queue) busyWith(of string) bool {
	return q.taken && q.of == of || slices.ContainsFunc(q.waiting, func(w *waiter) bool { return w.of == of })
}

// next gives the turn to who is to have it. The lock is held.
func (q *queue) next() {
	if q.taken {
		return
	}
	if len(q.waiting) == 0 {
		q.had, q.least = nil, 0
		return
	}
	at := 0
	for i, w := range q.waiting {
		best := q.waiting[at]
		if had, least := q.had[w.of], q.had[best.of]; had < least || had == least && w.age < best.age {
			at = i
		}
	}
	w := q.waiting[at]
	q.waiting = slices.Delete(q.waiting, at, at+1)
	q.taken, q.of, q.least = true, w.of, q.had[w.of]
	close(w.ready)
}
