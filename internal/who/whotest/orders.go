package whotest

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
)

// Orders is the tables of the orders to build anew, in memory.
type Orders struct {
	mu          sync.Mutex
	orders      map[string]domain.Order
	spaces      map[spaceKey]spaceRow
	collections map[[2]string]noted // by owner and file
	items       []noted
}

type spaceKey struct {
	kind   string
	number int64
	owner  string
}

type spaceRow struct{ reason string }

type noted struct {
	number int64
	row    domain.Rebuilt
}

// Start writes the order, unless one of its kind is running.
func (t *Orders) Start(_ context.Context, o domain.Order) (domain.Order, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if was, ok := t.orders[o.Kind]; ok && !was.Done {
		return was, false, nil
	}
	if t.orders == nil {
		t.orders = map[string]domain.Order{}
	}
	t.orders[o.Kind] = o
	return o, true, nil
}

// Orders gives the newest order of each kind.
func (t *Orders) Orders(context.Context) ([]domain.Order, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []domain.Order
	for _, o := range t.orders {
		for k, s := range t.spaces {
			if k.kind == o.Kind && k.number == o.Number {
				o.Followed++
				if s.reason != "" {
					o.FailedSpaces++
				}
			}
		}
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b domain.Order) int { return strings.Compare(a.Kind, b.Kind) })
	return out, nil
}

// Change writes what a running order is now.
func (t *Orders) Change(_ context.Context, number int64, o domain.Order, _ time.Time) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if was, ok := t.orders[o.Kind]; ok && was.Number == number && !was.Done {
		o.Followed, o.FailedSpaces = 0, 0
		t.orders[o.Kind] = o
		return true, nil
	}
	return false, nil
}

// Followed gives the spaces that have followed.
func (t *Orders) Followed(_ context.Context, kind string, number int64) (map[string]bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]bool{}
	for k := range t.spaces {
		if k.kind == kind && k.number == number {
			out[k.owner] = true
		}
	}
	return out, nil
}

// Follow notes that the space has followed.
func (t *Orders) Follow(_ context.Context, kind string, number int64, owner string, _ int, reason string, _ time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.spaces == nil {
		t.spaces = map[spaceKey]spaceRow{}
	}
	t.spaces[spaceKey{kind, number, owner}] = spaceRow{reason}
	return nil
}

// Collections gives what is noted for the collections of a space.
func (t *Orders) Collections(_ context.Context, number int64, owner string) (map[string]domain.Rebuilt, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]domain.Rebuilt{}
	for k, n := range t.collections {
		if k[0] == owner && n.number == number {
			out[k[1]] = n.row
		}
	}
	return out, nil
}

// Note writes how far a collection is.
func (t *Orders) Note(_ context.Context, number int64, r domain.Rebuilt, _ time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.collections == nil {
		t.collections = map[[2]string]noted{}
	}
	t.collections[[2]string{r.Owner, r.File}] = noted{number, r}
	return nil
}

// Refuse names an item whose text was not taken.
func (t *Orders) Refuse(_ context.Context, number int64, r domain.Rebuilt, _ time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.items = append(t.items, noted{number, r})
	return nil
}

// Failed gives the spaces and collections that failed.
func (t *Orders) Failed(_ context.Context, kind string, number int64) ([]domain.Rebuilt, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []domain.Rebuilt
	for k, s := range t.spaces {
		if k.kind == kind && k.number == number && s.reason != "" {
			out = append(out, domain.Rebuilt{Owner: k.owner, State: domain.RebuildFailed, Reason: s.reason})
		}
	}
	for _, n := range t.collections {
		if n.number == number && (n.row.State == domain.RebuildFailed || n.row.State == domain.RebuildWaiting) {
			out = append(out, n.row)
		}
	}
	for _, n := range t.items {
		if n.number == number {
			out = append(out, n.row)
		}
	}
	slices.SortFunc(out, func(a, b domain.Rebuilt) int { return strings.Compare(a.Owner+a.File, b.Owner+b.File) })
	return out, nil
}

// Finish notes that every space has followed.
func (t *Orders) Finish(_ context.Context, kind string, number int64, _ time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if o, ok := t.orders[kind]; ok && o.Number == number {
		o.Done, o.Held = true, ""
		t.orders[kind] = o
	}
	return nil
}

// Forget removes what is noted of a space.
func (t *Orders) Forget(_ context.Context, owner string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.spaces, func(k spaceKey, _ spaceRow) bool { return k.owner == owner })
	maps.DeleteFunc(t.collections, func(k [2]string, _ noted) bool { return k[0] == owner })
	t.items = slices.DeleteFunc(t.items, func(n noted) bool { return n.row.Owner == owner })
	return nil
}
