package space

import (
	"context"
	"io"
	"slices"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
)

// migrateTries is how often a version is tried again after somebody else wrote in the same moment.
const migrateTries = 5

// Made is the file that a step makes. Body gives its bytes from the start each time; Close ends its use.
type Made struct {
	Kind  string
	Body  func() io.Reader
	Size  int64
	Close func()
}

// Whole says whether the space is finished. One whose header names a template was begun with it and is finished by its
// first commit, from whichever template that is: nobody may see it before.
func (sp *Space) Whole(ctx context.Context, h Header) (bool, error) {
	if h.Template == nil {
		return true, nil
	}
	if st := sp.held(); st != nil && st.Head > 0 {
		return true, nil
	}
	st, err := sp.State(ctx)
	return err == nil && st.Head > 0, err
}

// Maker makes the file of a step.
type Maker func(context.Context, domain.Step) (Made, error)

// Begin writes the first commit of a space that was begun: what version 1 of a template makes, or nothing for the zero
// value, which is no template. It gives false when the space has a commit by now, whatever is in it.
func Begin(ctx context.Context, sp *Space, from domain.TemplateRef, steps []domain.Step, maker Maker) (bool, error) {
	return migrate(ctx, sp, 0, from, steps, maker, true, nil)
}

// longest is the most changes of a migration's commit; a test makes it small.
var longest = domain.MaxLongChanges

// tooManyFiles is why a version is not run on a space: it changes more files than one commit holds.
const tooManyFiles = "too_many_files"

// Alter runs the statements of an sql step on a copy of a table file and gives the file as it is then. It gives nil
// when the step says that there is nothing to do.
type Alter func(ctx context.Context, s domain.Step, body io.Reader, size int64) (*Made, error)

// Migrate brings a space from the version before to to, in one commit of Muninn's own that also records the version:
// all of it or nothing. A step whose path is taken makes nothing. It says whether this call wrote the commit; a space
// that has the version already is left as it is.
func Migrate(ctx context.Context, sp *Space, to domain.TemplateRef, steps []domain.Step, maker Maker, alter ...Alter) (bool, error) {
	return migrate(ctx, sp, to.Version-1, to, steps, maker, false, append(alter, nil)[0])
}

// MigrateFrom is Migrate for a space at the version after, which need not be the one before to: a version that was
// corrected is passed over.
func MigrateFrom(ctx context.Context, sp *Space, after int, to domain.TemplateRef, steps []domain.Step, maker Maker, alter Alter) (bool, error) {
	return migrate(ctx, sp, after, to, steps, maker, false, alter)
}

// Planned is one change that a version would make.
type Planned struct {
	Op   string `json:"op"`
	Path string `json:"path"`
	From string `json:"from,omitempty"`
}

// Try says what the steps would change in the space as it is, with everything run and nothing committed.
func Try(ctx context.Context, sp *Space, steps []domain.Step, maker Maker, alter Alter) ([]Planned, error) {
	if err := domain.CheckStored(steps); err != nil {
		return nil, err
	}
	st, err := sp.State(ctx)
	if err != nil {
		return nil, err
	}
	p := &planner{sp: sp, steps: steps, maker: maker, alter: alter, made: make([]*Made, len(steps))}
	defer p.close()
	changes, told, err := p.changes(ctx, st)
	if err != nil {
		return nil, err
	}
	for _, c := range changes {
		if c.Body == nil {
			continue
		}
		if _, err := io.Copy(io.Discard, c.Body); err != nil {
			return nil, err
		}
	}
	return told, nil
}

// planner holds what was made for the changes of one version: the files of new things for every try, those of altered
// tables for one.
type planner struct {
	sp      *Space
	steps   []domain.Step
	maker   Maker
	alter   Alter
	made    []*Made
	altered []*Made
}

func (p *planner) close() {
	for _, m := range append(p.made, p.altered...) {
		if m != nil {
			m.Close()
		}
	}
	p.made, p.altered = make([]*Made, len(p.steps)), nil
}

func (p *planner) changes(ctx context.Context, st *domain.State) ([]Change, []Planned, error) {
	changes, told := []Change{}, []Planned{}
	for _, m := range p.altered {
		m.Close()
	}
	p.altered = nil
	// The sql steps of one file make one put.
	altered := map[string]int{}
	for i, s := range p.steps {
		switch s.Step {
		case domain.StepMove:
			for _, m := range moves(st, s) {
				// Seen: a rename does not change the version of a file, and must not be written over either.
				changes = append(changes, Change{Op: domain.OpMove, FileID: m.file.ID, Path: m.to, Base: m.file.Newest(), Seen: st.Head})
				told = append(told, Planned{Op: domain.OpMove, Path: m.to, From: m.file.Path})
			}
		case domain.StepSQL:
			f := st.At(s.Path)
			// A table that the user removed or renamed is left alone: there is nothing of theirs to bring up.
			if f == nil || f.DeletedAt != nil {
				continue
			}
			if f.Kind != domain.KindTable || p.alter == nil {
				return nil, nil, errs.New("sql_refused", map[string]any{"reason": "not_a_table"})
			}
			at, again := altered[f.ID]
			var body io.Reader
			var size int64
			if again {
				body, size = p.altered[at].Body(), p.altered[at].Size
			} else {
				v := f.Versions[len(f.Versions)-1]
				from, err := p.sp.OpenObject(ctx, v.Object)
				if err != nil {
					return nil, nil, err
				}
				defer func() { _ = from.Close() }()
				body, size = from, v.Size
			}
			m, err := p.alter(ctx, s, body, size)
			if err != nil {
				return nil, nil, err
			}
			if m == nil {
				continue
			}
			p.altered = append(p.altered, m)
			altered[f.ID] = len(p.altered) - 1
		default:
			if occupied(st, s) {
				continue
			}
			if p.made[i] == nil {
				m, err := p.maker(ctx, s)
				if err != nil {
					return nil, nil, err
				}
				p.made[i] = &m
			}
			changes = append(changes, Change{Op: domain.OpPut, Path: s.Target(), Kind: p.made[i].Kind, Body: p.made[i].Body(), Size: p.made[i].Size})
			told = append(told, Planned{Op: domain.OpPut, Path: s.Target()})
		}
	}
	for _, s := range p.steps {
		if s.Step != domain.StepSQL {
			continue
		}
		f := st.At(s.Path)
		if f == nil {
			continue
		}
		at, there := altered[f.ID]
		if !there {
			continue
		}
		delete(altered, f.ID)
		// The base is the version that was read: what the user writes meanwhile is not written over.
		changes = append(changes, Change{Op: domain.OpPut, FileID: f.ID, Kind: f.Kind, Base: f.Newest(), Seen: st.Head,
			Body: p.altered[at].Body(), Size: p.altered[at].Size})
		told = append(told, Planned{Op: domain.OpPut, Path: f.Path})
	}
	return changes, told, nil
}

type moved struct {
	file *domain.File
	to   string
}

// moves are what a move step moves: a file, or every file under a folder; nothing when there is nothing at the old
// path, or anything at the new one.
func moves(st *domain.State, s domain.Step) []moved {
	from, to := strings.ToLower(s.From), strings.ToLower(s.To)
	var out []moved
	for p, id := range st.ByPath {
		if p == to || strings.HasPrefix(p, to+"/") || strings.HasPrefix(to, p+"/") {
			return nil
		}
		if f := st.Files[id]; p == from {
			out = append(out, moved{f, s.To})
		} else if strings.HasPrefix(p, from+"/") {
			out = append(out, moved{f, s.To + f.Path[len(s.From):]})
		}
	}
	slices.SortFunc(out, func(a, b moved) int { return strings.Compare(a.to, b.to) })
	return out
}

func migrate(ctx context.Context, sp *Space, after int, to domain.TemplateRef, steps []domain.Step, maker Maker, first bool, alter Alter) (bool, error) {
	// Muninn may write where a template may not, so the commit would not refuse such a path.
	if err := domain.CheckStored(steps); err != nil {
		return false, err
	}
	p := &planner{sp: sp, steps: steps, maker: maker, alter: alter, made: make([]*Made, len(steps))}
	defer p.close()
	opts := []Option{long}
	if first {
		opts = append(opts, firstOnly)
	}
	var last error
	for range migrateTries {
		st, err := sp.State(ctx)
		if err != nil {
			return false, err
		}
		has := st.Template
		switch {
		case first && st.Head > 0, !first && has.ID == to.ID && has.Version >= to.Version:
			return false, nil
		case !first && (has.Version != after || has.Version > 0 && has.ID != to.ID):
			return false, errs.New("internal_error")
		}
		changes, _, err := p.changes(ctx, st)
		if err != nil {
			return false, err
		}
		if len(changes) >= longest {
			return false, errs.New("invalid_request", map[string]any{"reason": tooManyFiles})
		}
		changes = append(changes, Change{Op: domain.OpTemplate, TemplateID: to.ID, Version: to.Version, After: has.Version})
		_, _, last = sp.Commit(ctx, muninnAuthor, changes, opts...)
		if last == nil {
			return true, nil
		}
		// Somebody else wrote: a file where this one would go, one that was altered, or the version itself.
		if !errs.Is(last, "version_conflict") && !errs.Is(last, "path_invalid") {
			return false, last
		}
	}
	return false, last
}

// occupied says whether there is a file where the step would make one. A folder is there when a file is under it.
func occupied(st *domain.State, s domain.Step) bool {
	if _, there := st.ByPath[strings.ToLower(s.Target())]; there {
		return true
	}
	if s.Step != domain.StepFolder {
		return false
	}
	under := strings.ToLower(s.Path) + "/"
	for p := range st.ByPath {
		if strings.HasPrefix(p, under) {
			return true
		}
	}
	return false
}
