package whotest

import (
	"cmp"
	"context"
	"slices"
	"sync"

	"github.com/iRavenIO/muninn/internal/domain"
)

// Views is the table of sections in memory, with the conditions of its statements.
type Views struct {
	mu   sync.Mutex
	rows map[string]domain.View
}

// List implements who.Views.
func (t *Views) List(context.Context) ([]domain.View, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := []domain.View{}
	for _, v := range t.rows {
		v.Groups = slices.Clone(v.Groups)
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b domain.View) int { return cmp.Or(a.Position-b.Position, cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

// Get implements who.Views.
func (t *Views) Get(_ context.Context, id string) (domain.View, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, found := t.rows[id]
	v.Groups = slices.Clone(v.Groups)
	return v, found, nil
}

// Insert implements who.Views.
func (t *Views) Insert(_ context.Context, v domain.View) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.rows) >= domain.MaxViews {
		return domain.ErrTooMany
	}
	if t.rows == nil {
		t.rows = map[string]domain.View{}
	}
	v.Position = 1
	for _, r := range t.rows {
		v.Position = max(v.Position, r.Position+1)
	}
	t.rows[v.ID] = v
	return nil
}

// Update implements who.Views.
func (t *Views) Update(_ context.Context, v domain.View, was int64) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	old, found := t.rows[v.ID]
	if !found || old.Version != was {
		return false, nil
	}
	v.Position = old.Position
	t.rows[v.ID] = v
	return true, nil
}

// Delete implements who.Views.
func (t *Views) Delete(_ context.Context, id string) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, found := t.rows[id]
	delete(t.rows, id)
	return found, nil
}

// Order implements who.Views.
func (t *Views) Order(_ context.Context, ids []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, id := range ids {
		if v, found := t.rows[id]; found {
			v.Position = i + 1
			t.rows[id] = v
		}
	}
	return nil
}
