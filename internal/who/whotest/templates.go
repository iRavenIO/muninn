package whotest

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/errs"
)

// Templates is the tables of templates in memory, with the conditions of their statements. It makes the files of a
// template too, without SQLite: the body of a table is its statements.
type Templates struct {
	mu    sync.Mutex
	rows  map[string]domain.Template
	down  bool
	fault error
	of    map[string]error
	made  int
	// Before, if set, runs before each call, without the lock. It is set before the first use.
	Before func(call string)
}

// SetDown makes every statement fail, as with rqlite without a leader.
func (t *Templates) SetDown(down bool) { t.mu.Lock(); defer t.mu.Unlock(); t.down = down }

// SetFault makes every table of a template fail while its space is made.
func (t *Templates) SetFault(err error) { t.mu.Lock(); defer t.mu.Unlock(); t.fault = err }

// SetFaultOf makes the tables of one template alone fail; nil ends it.
func (t *Templates) SetFaultOf(id string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.of == nil {
		t.of = map[string]error{}
	}
	t.of[id] = err
}

// Made is how many tables were made for spaces so far.
func (t *Templates) Made() int { t.mu.Lock(); defer t.mu.Unlock(); return t.made }

func (t *Templates) do(call string, f func() error) error {
	if t.Before != nil {
		t.Before(call)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.down {
		return errs.New("store_unavailable", map[string]any{"store": "small"})
	}
	if t.rows == nil {
		t.rows = map[string]domain.Template{}
	}
	return f()
}

// revision is what the tables compute from a stored row.
func revision(v domain.TemplateVersion) string {
	r, _ := domain.RevisionOf(v.Steps, v.Corrects)
	return r
}

func without(t domain.Template) domain.Template {
	t.Versions = slices.Clone(t.Versions)
	for i := range t.Versions {
		t.Versions[i].Revision = revision(t.Versions[i])
		t.Versions[i].Steps = nil
	}
	return t
}

// Start implements who.Templates.
func (t *Templates) Start(_ context.Context, use, id string) (out domain.TemplateStart, found bool, err error) {
	err = t.do("start", func() error {
		for _, r := range t.rows {
			if r.For != use || id == "" && !r.Default || id != "" && r.ID != id {
				continue
			}
			for _, v := range r.Versions {
				if v.State == domain.VersionActive && v.Version > out.Version {
					out, found = domain.TemplateStart{TemplateRef: domain.TemplateRef{ID: r.ID, Version: v.Version}, Used: r.Used}, true
				}
			}
		}
		return nil
	})
	return
}

// Steps implements who.Templates.
func (t *Templates) Steps(_ context.Context, ref domain.TemplateRef) (out []domain.Step, err error) {
	err = t.do("steps", func() error {
		for _, v := range t.rows[ref.ID].Versions {
			if v.Version == ref.Version {
				out = v.Steps
				return nil
			}
		}
		return errs.New("internal_error")
	})
	return
}

// Use implements who.Templates.
func (t *Templates) Use(_ context.Context, id string, _ time.Time) (done bool, err error) {
	err = t.do("use", func() error {
		if r, ok := t.rows[id]; ok {
			r.Used, done = true, true
			t.rows[id] = r
		}
		return nil
	})
	return
}

// List implements who.Templates.
func (t *Templates) List(context.Context) (out []domain.Template, err error) {
	err = t.do("list", func() error {
		for _, r := range t.rows {
			listed := without(r)
			for i := range listed.Versions {
				listed.Versions[i].Revision = "" // the list reads no steps
			}
			out = append(out, listed)
		}
		slices.SortFunc(out, func(a, b domain.Template) int { return strings.Compare(a.Name, b.Name) })
		return nil
	})
	return
}

// Row implements who.Templates.
func (t *Templates) Row(_ context.Context, id string) (out domain.Template, found bool, err error) {
	err = t.do("row", func() error { out, found = t.rows[id]; out = without(out); return nil })
	return
}

func (t *Templates) put(row domain.Template) error {
	for _, r := range t.rows {
		if r.Name == row.Name && r.ID != row.ID {
			return domain.ErrNameTaken
		}
	}
	if row.Default {
		for id, r := range t.rows {
			if r.For == row.For && r.Default && id != row.ID {
				r.Default, r.Version = false, r.Version+1
				t.rows[id] = r
			}
		}
	}
	t.rows[row.ID] = row
	return nil
}

// Insert implements who.Templates.
func (t *Templates) Insert(_ context.Context, row domain.Template) error {
	return t.do("insert", func() error {
		if len(t.rows) >= domain.MaxTemplates {
			return domain.ErrTooMany
		}
		return t.put(row)
	})
}

// Update implements who.Templates.
func (t *Templates) Update(_ context.Context, row domain.Template, was int64) (done bool, err error) {
	err = t.do("update", func() error {
		old, ok := t.rows[row.ID]
		if !ok || old.Version != was {
			return nil
		}
		old.Name, old.Default, old.Version, old.UpdatedAt, done = row.Name, row.Default, row.Version, row.UpdatedAt, true
		return t.put(old)
	})
	return
}

// Delete implements who.Templates.
func (t *Templates) Delete(_ context.Context, id string) (gone bool, err error) {
	err = t.do("delete", func() error {
		if !t.rows[id].Used {
			delete(t.rows, id)
			gone = true
		}
		return nil
	})
	return
}

// Check implements who.TemplateFiles.
func (t *Templates) Check(_ context.Context, _ string, steps []domain.Step) error {
	return domain.CheckSteps(steps)
}

// Altering implements who.TemplateFiles: a test of the gate has no tables to alter.
func (t *Templates) Altering(string) space.Alter { return nil }

// CheckNext implements who.TemplateFiles.
func (t *Templates) CheckNext(_ context.Context, _ [][]domain.Step, steps []domain.Step, _ bool) error {
	return domain.CheckSteps(steps)
}

// AddVersion implements who.Templates.
func (t *Templates) AddVersion(_ context.Context, id string, v domain.TemplateVersion) (done bool, err error) {
	err = t.do("add_version", func() error {
		r, ok := t.rows[id]
		if !ok || slices.ContainsFunc(r.Versions, func(x domain.TemplateVersion) bool {
			return x.Version == v.Version || x.State == domain.VersionDraft
		}) {
			return nil
		}
		r.Versions, done = append(slices.Clone(r.Versions), v), true
		t.rows[id] = r
		return nil
	})
	return
}

// SetSteps implements who.Templates.
func (t *Templates) SetSteps(_ context.Context, ref domain.TemplateRef, steps []domain.Step, corrects int, _ time.Time, was string) (done bool, err error) {
	err = t.do("set_steps", func() error {
		r := t.rows[ref.ID]
		r.Versions = slices.Clone(r.Versions)
		for i, v := range r.Versions {
			if v.Version == ref.Version && v.State == domain.VersionDraft && (was == "" || revision(v) == was) {
				r.Versions[i].Steps, r.Versions[i].Corrects, done = steps, corrects, true
				t.rows[ref.ID] = r
			}
		}
		return nil
	})
	return
}

// Move implements who.Templates.
func (t *Templates) Move(_ context.Context, ref domain.TemplateRef, from, to string, at time.Time, was string) (done bool, err error) {
	err = t.do("move", func() error {
		r := t.rows[ref.ID]
		r.Versions = slices.Clone(r.Versions)
		at1 := slices.IndexFunc(r.Versions, func(v domain.TemplateVersion) bool { return v.Version == ref.Version })
		if at1 < 0 || was != "" && revision(r.Versions[at1]) != was {
			return nil
		}
		if r.Versions[at1].State == to {
			done = true
			return nil
		}
		if r.Versions[at1].State == domain.VersionDraft && from == domain.VersionDraft {
			for i, v := range r.Versions {
				if v.State == domain.VersionWaiting && v.Version == r.Versions[at1].Corrects {
					r.Versions[i].State = domain.VersionPast
				}
			}
		}
		if r.Versions[at1].State != from || to == domain.VersionWaiting &&
			slices.ContainsFunc(r.Versions, func(v domain.TemplateVersion) bool { return v.State == domain.VersionWaiting }) {
			return nil
		}
		if to == domain.VersionActive {
			for i, v := range r.Versions {
				if v.State == domain.VersionActive {
					r.Versions[i].State = domain.VersionPast
				}
			}
			r.Versions[at1].ActivatedAt = at
		}
		r.Versions[at1].State, done = to, true
		t.rows[ref.ID] = r
		return nil
	})
	return
}

// Count implements who.Templates.
func (t *Templates) Count(_ context.Context, ref domain.TemplateRef, done, failed int64) error {
	return t.do("count", func() error {
		r := t.rows[ref.ID]
		r.Versions = slices.Clone(r.Versions)
		for i, v := range r.Versions {
			if v.Version == ref.Version {
				r.Versions[i].SpacesDone, r.Versions[i].SpacesFailed = done, failed
				t.rows[ref.ID] = r
			}
		}
		return nil
	})
}

// Making implements who.TemplateFiles.
func (t *Templates) Making(of string) func(context.Context, domain.Step) (space.Made, error) {
	return func(ctx context.Context, s domain.Step) (space.Made, error) { return t.file(ctx, of, s) }
}

func (t *Templates) file(ctx context.Context, of string, s domain.Step) (space.Made, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return space.Made{}, err
	}
	body, kind := s.Text, domain.KindNote
	switch s.Step {
	case domain.StepTable:
		t.made++
		if t.fault != nil {
			return space.Made{}, t.fault
		}
		if err := t.of[of]; err != nil {
			return space.Made{}, err
		}
		body, kind = strings.Join(s.Statements, ";"), domain.KindTable
	case domain.StepFolder:
		kind = domain.KindBlob
	case domain.StepCollection:
		body, kind = "{}", domain.KindVectors
	}
	return space.Made{Kind: kind, Body: func() io.Reader { return strings.NewReader(body) }, Size: int64(len(body)), Close: func() {}}, nil
}
