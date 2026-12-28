// Package whotest has what tests of the routes and of the gate put in the place of rqlite and Heimdall.
package whotest

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
)

// Table is the table of shared spaces in memory, with the conditions of its statements.
type Table struct {
	mu    sync.Mutex
	rows  map[string]domain.SharedRow
	down  bool
	Clock interface{ Now() time.Time }
}

// SetDown makes every statement fail, as with rqlite without a leader.
func (t *Table) SetDown(down bool) { t.mu.Lock(); defer t.mu.Unlock(); t.down = down }

// Put sets a row as a test wants it.
func (t *Table) Put(row domain.SharedRow) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.rows == nil {
		t.rows = map[string]domain.SharedRow{}
	}
	if row.Version == 0 {
		row.Version = 1
	}
	if row.Name == "" {
		row.Name = row.ID
	}
	t.rows[row.ID] = row
}

// Held gives a row as it stands.
func (t *Table) Held(id string) domain.SharedRow { t.mu.Lock(); defer t.mu.Unlock(); return t.rows[id] }

func (t *Table) do(f func() error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.down {
		return errs.New("store_unavailable", map[string]any{"store": "small"})
	}
	if t.rows == nil {
		t.rows = map[string]domain.SharedRow{}
	}
	return f()
}

func (t *Table) some(keep func(domain.SharedRow) bool) []domain.SharedRow {
	var out []domain.SharedRow
	for _, r := range t.rows {
		if keep(r) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b domain.SharedRow) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func usable(r domain.SharedRow) bool { return !r.Deleted && !r.Making }

// Get implements who.SharedSpaces.
func (t *Table) Get(_ context.Context, id string) (out domain.SharedSpace, found bool, err error) {
	err = t.do(func() error {
		if r, ok := t.rows[id]; ok && usable(r) {
			out, found = r.SharedSpace, true
		}
		return nil
	})
	return
}

// List implements who.SharedSpaces.
func (t *Table) List(context.Context) (out []domain.SharedSpace, err error) {
	err = t.do(func() error {
		for _, r := range t.some(usable) {
			out = append(out, r.SharedSpace)
		}
		return nil
	})
	return
}

// Row implements who.SharedTable.
func (t *Table) Row(_ context.Context, id string) (out domain.SharedRow, found bool, err error) {
	err = t.do(func() error { out, found = t.rows[id]; return nil })
	return
}

// Named implements who.SharedTable.
func (t *Table) Named(_ context.Context, name string) (out domain.SharedRow, found bool, err error) {
	err = t.do(func() error {
		if got := t.some(func(r domain.SharedRow) bool { return r.Name == name }); len(got) > 0 {
			out, found = got[0], true
		}
		return nil
	})
	return
}

// Rows implements who.SharedTable.
func (t *Table) Rows(context.Context) (out []domain.SharedRow, err error) {
	err = t.do(func() error {
		out = t.some(func(r domain.SharedRow) bool { return !r.Deleted || !r.HeaderRemoved })
		return nil
	})
	return
}

func (t *Table) taken(row domain.SharedRow) bool {
	return len(t.some(func(r domain.SharedRow) bool { return r.Name == row.Name && r.ID != row.ID })) > 0
}

// Insert implements who.SharedTable.
func (t *Table) Insert(_ context.Context, row domain.SharedRow) error {
	return t.do(func() error {
		if t.taken(row) {
			return domain.ErrNameTaken
		}
		if len(t.some(func(r domain.SharedRow) bool { return !r.Deleted || !r.HeaderRemoved })) >= domain.MaxShared {
			return domain.ErrTooMany
		}
		t.rows[row.ID] = row
		return nil
	})
}

// Update implements who.SharedTable.
func (t *Table) Update(_ context.Context, row domain.SharedRow, was int64) (done bool, err error) {
	err = t.do(func() error {
		old, ok := t.rows[row.ID]
		if !ok || old.Deleted || old.Version != was {
			return nil
		}
		if t.taken(row) {
			return domain.ErrNameTaken
		}
		t.rows[row.ID], done = row, true
		return nil
	})
	return
}

// Finish implements who.SharedTable.
func (t *Table) Finish(_ context.Context, id string) (done bool, err error) {
	err = t.do(func() error {
		if r, ok := t.rows[id]; ok && !r.Deleted {
			r.Making, done = false, true
			t.rows[id] = r
		}
		return nil
	})
	return
}

// Remove implements who.SharedTable.
func (t *Table) Remove(_ context.Context, id string, at time.Time) (done bool, err error) {
	err = t.do(func() error {
		if r, ok := t.rows[id]; ok && !r.Deleted {
			r.Deleted, r.Name, r.Version, r.UpdatedAt, done = true, id, r.Version+1, at, true
			t.rows[id] = r
		}
		return nil
	})
	return
}

// HeaderRemoved implements who.SharedTable.
func (t *Table) HeaderRemoved(_ context.Context, id string) error {
	return t.do(func() error {
		r := t.rows[id]
		r.HeaderRemoved = r.Deleted
		t.rows[id] = r
		return nil
	})
}

// Groups is the list of groups that Heimdall would publish.
type Groups struct {
	mu      sync.Mutex
	groups  []string
	unknown bool
}

// Set replaces the list; with no argument there is no group.
func (g *Groups) Set(groups ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.groups, g.unknown = groups, false
}

// Forget is a record that is not there.
func (g *Groups) Forget() { g.mu.Lock(); defer g.mu.Unlock(); g.unknown = true }

// Existing implements who.Groups.
func (g *Groups) Existing(context.Context) (map[string]bool, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.unknown {
		return nil, false, nil
	}
	out := map[string]bool{}
	for _, id := range g.groups {
		out[id] = true
	}
	return out, true, nil
}
