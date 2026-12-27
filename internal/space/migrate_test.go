package space

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// maker makes a file of every step from the words of the step, and counts what is still open.
type maker struct {
	open atomic.Int64
	made atomic.Int64
	err  error
}

func (m *maker) make(_ context.Context, s domain.Step) (Made, error) {
	if m.err != nil && s.Step == domain.StepTable {
		return Made{}, m.err
	}
	body := s.Text + strings.Join(s.Statements, ";")
	m.open.Add(1)
	m.made.Add(1)
	kinds := map[string]string{domain.StepNote: domain.KindNote, domain.StepTable: domain.KindTable,
		domain.StepFolder: domain.KindBlob, domain.StepCollection: domain.KindVectors}
	return Made{Kind: kinds[s.Step], Body: func() io.Reader { return strings.NewReader(body) }, Size: int64(len(body)),
		Close: func() { m.open.Add(-1) }}, nil
}

var steps = []domain.Step{
	{Step: domain.StepFolder, Path: "inbox"},
	{Step: domain.StepNote, Path: "notes/a.md", Text: "see [[b]] #tag"},
	{Step: domain.StepTable, Path: "data/main.db", Statements: []string{"one", "two"}},
	{Step: domain.StepCollection, Path: "docs", Dimension: 3},
}

func pathsOf(st *domain.State) []string {
	out := []string{}
	for _, f := range st.Files {
		out = append(out, f.Path)
	}
	slices.Sort(out)
	return out
}

func TestTemplateChange_RecordedInCommit(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp, m, id := w.space(), &maker{}, ids.New("tpl")
		done, err := Migrate(t.Context(), sp, domain.TemplateRef{ID: id, Version: 1}, steps, m.make)
		require.NoError(t, err)
		require.True(t, done)
		require.Zero(t, m.open.Load())

		st := state(t, w.space())
		require.Equal(t, uint64(1), st.Head, "one commit holds all of it")
		require.Equal(t, domain.TemplateRef{ID: id, Version: 1}, st.Template)
		require.Equal(t, []string{"data/main.db", "docs.vec/collection.json", "inbox/.keep", "notes/a.md"}, pathsOf(st))
		require.Equal(t, []string{"tag"}, st.At("notes/a.md").Tags)
		require.Equal(t, domain.KindTable, st.At("data/main.db").Kind)
		require.Equal(t, "one;two", content(t, sp, st.At("data/main.db").Versions[0].Object))

		list, err := sp.Commits(t.Context(), 0, 1, 1)
		require.NoError(t, err)
		require.Equal(t, "muninn", list[0].Author)
		last := list[0].Changes[len(steps)]
		b, err := json.Marshal(last)
		require.NoError(t, err)
		require.JSONEq(t, `{"op":"template","id":"`+id+`","version":1}`, string(b))

		// What was written is encrypted with the key of the space like any other file.
		for _, name := range w.mem.under(w.key("")) {
			if name != w.key(HeaderName) {
				require.NotContains(t, string(w.mem.objects[name]), "one;two")
			}
		}

		// Again it does nothing.
		done, err = Migrate(t.Context(), w.space(), domain.TemplateRef{ID: id, Version: 1}, steps, m.make)
		require.NoError(t, err)
		require.False(t, done)
		require.Equal(t, uint64(1), state(t, sp).Head)
	})
}

func TestMigrate_VersionsInOrder(t *testing.T) {
	w := newWorld(t, true)
	sp, m, id, other := w.space(), &maker{}, ids.New("tpl"), ids.New("tpl")
	run := func(id string, version int, steps ...domain.Step) error {
		_, err := Migrate(t.Context(), sp, domain.TemplateRef{ID: id, Version: version}, steps, m.make)
		return err
	}
	require.Error(t, run(id, 2, steps...), "the first is missing")
	require.Zero(t, state(t, sp).Head)
	require.NoError(t, run(id, 1, steps...))
	require.Error(t, run(id, 3))
	require.Error(t, run(other, 2))
	require.Error(t, run(other, 1))
	require.Equal(t, uint64(1), state(t, sp).Head)

	// The next one takes nothing from what is there.
	require.NoError(t, run(id, 2, domain.Step{Step: domain.StepNote, Path: "NOTES/A.md", Text: "new"},
		domain.Step{Step: domain.StepFolder, Path: "Notes"}, domain.Step{Step: domain.StepNote, Path: "notes/c.md", Text: "c"}))
	st := state(t, sp)
	require.Equal(t, 2, st.Template.Version)
	require.Equal(t, []string{"data/main.db", "docs.vec/collection.json", "inbox/.keep", "notes/a.md", "notes/c.md"}, pathsOf(st))
	require.Equal(t, 1, st.At("notes/a.md").Newest())

	// Nor does the commit itself take another version than the next, whoever asks for it.
	for _, c := range []Change{{Op: domain.OpTemplate, TemplateID: id, Version: 4}, {Op: domain.OpTemplate, TemplateID: id, Version: 2},
		{Op: domain.OpTemplate, TemplateID: other, Version: 3}, {Op: domain.OpTemplate, TemplateID: other, Version: 1}} {
		_, _, err := sp.Commit(t.Context(), "muninn", []Change{c})
		require.Equal(t, "version_conflict", refusal(t, err).Code)
	}
}

func TestMigrate_AStepThatFails_LeavesNothing(t *testing.T) {
	w := newWorld(t, true)
	before := w.mem.under("")
	for _, why := range []error{errs.New("sql_refused"), context.Canceled} {
		m := &maker{err: why}
		done, err := Migrate(t.Context(), w.space(), domain.TemplateRef{ID: ids.New("tpl"), Version: 1}, steps, m.make)
		require.ErrorIs(t, err, why)
		require.False(t, done)
		require.Zero(t, m.open.Load())
		require.Equal(t, before, w.mem.under(""))
	}
	m := &maker{}
	_, err := Migrate(t.Context(), w.space(), domain.TemplateRef{ID: ids.New("tpl"), Version: 1},
		[]domain.Step{{Step: domain.StepNote, Path: ".muninn/x.md"}}, m.make)
	require.Error(t, err, "Muninn may write there, a template may not")
	require.Zero(t, m.made.Load())
	require.Equal(t, before, w.mem.under(""))
}

func TestMigrate_EightCopiesAtOnce(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		id, m := ids.New("tpl"), &maker{}
		var did atomic.Int64
		var wg sync.WaitGroup
		for range 8 {
			sp := w.space()
			wg.Go(func() {
				done, err := Migrate(context.Background(), sp, domain.TemplateRef{ID: id, Version: 1}, steps, m.make)
				// Time jumps in this world whenever nobody holds the lock: who waited too long by it asks again.
				for errs.Is(err, "cache_unavailable") {
					done, err = Migrate(context.Background(), sp, domain.TemplateRef{ID: id, Version: 1}, steps, m.make)
				}
				if err != nil {
					t.Error(err)
				}
				if done {
					did.Add(1)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, did.Load())
		st := state(t, w.space())
		require.Equal(t, uint64(1), st.Head)
		require.Len(t, st.Files, len(steps))
		whole(t, w.space(), st)
		require.Zero(t, m.open.Load())
	})
}

// A user who writes in the same moment keeps what they wrote, and the version comes after it.
func TestMigrate_BesideAWriter(t *testing.T) {
	w := newWorld(t, true)
	a, b := w.space(), w.space()
	between(w, func() { must(t, b, create("notes/a.md", "mine")) })
	done, err := Migrate(t.Context(), a, domain.TemplateRef{ID: ids.New("tpl"), Version: 1}, steps, (&maker{}).make)
	require.NoError(t, err)
	require.True(t, done)
	st := state(t, w.space())
	require.Equal(t, uint64(2), st.Head)
	require.Equal(t, "mine", content(t, b, st.At("notes/a.md").Versions[0].Object))
}

func TestCreateFrom_HeaderNamesTheTemplate(t *testing.T) {
	b := &bucket{objects: map[string][]byte{}}
	c, id, tpl := creator(b, true, nil), userID(t), &Template{ID: ids.New("tpl"), Version: 2}
	h, err := c.CreateFrom(t.Context(), id, tpl)
	require.NoError(t, err)
	require.Equal(t, &Template{ID: tpl.ID}, h.Template, "nothing is reached before a commit says so")
	// The header that is there counts.
	h, err = c.CreateFrom(t.Context(), id, &Template{ID: ids.New("tpl"), Version: 1})
	require.NoError(t, err)
	require.Equal(t, &Template{ID: tpl.ID}, h.Template)
	h, err = c.Create(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, &Template{ID: tpl.ID}, h.Template)
}

// Whole says whether a space has what its header says it is made from.
func TestWhole(t *testing.T) {
	w := newWorld(t, true)
	whole := func(h Header) bool {
		t.Helper()
		ok, err := w.copyOf().Space(w.id, h).Whole(t.Context(), h)
		require.NoError(t, err)
		return ok
	}
	require.True(t, whole(w.header), "nothing was asked for")
	h := w.header
	h.Template = &Template{ID: ids.New("tpl"), Version: 2}
	sp := w.copyOf().Space(w.id, h)
	ok, err := sp.Whole(t.Context(), h)
	require.NoError(t, err)
	require.False(t, ok)
	did, err := Begin(t.Context(), w.space(), domain.TemplateRef{ID: ids.New("tpl"), Version: 1}, nil, (&maker{}).make)
	require.NoError(t, err)
	require.True(t, did)
	require.True(t, whole(h), "the header says that it was begun, and not from what it was made")
	ok, err = sp.Whole(t.Context(), h)
	require.NoError(t, err)
	require.True(t, ok, "also for who looked before")
}

// Of those that begin a space at once, each from another template and one from none, one alone does.
func TestBegin_TheFirstCommitAlone(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		_, _, err := w.space().Commit(t.Context(), "muninn", []Change{{Op: domain.OpTemplate}})
		require.Equal(t, "invalid_request", refusal(t, err).Code, "none is for Begin alone")
		var did atomic.Int64
		var wg sync.WaitGroup
		for i := range 6 {
			sp, m, ref, list := w.space(), &maker{}, domain.TemplateRef{ID: ids.New("tpl"), Version: 1}, steps
			if i == 0 {
				ref, list = domain.TemplateRef{}, nil
			}
			wg.Go(func() {
				done, err := Begin(context.Background(), sp, ref, list, m.make)
				for errs.Is(err, "cache_unavailable") { // time jumps in this world
					done, err = Begin(context.Background(), sp, ref, list, m.make)
				}
				if err != nil {
					t.Error(err)
				}
				if done {
					did.Add(1)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, did.Load())
		require.EqualValues(t, 1, state(t, w.space()).Head)

		// Nor after a user has written, nor by the commit itself.
		did2, err := Begin(t.Context(), w.space(), domain.TemplateRef{ID: ids.New("tpl"), Version: 1}, steps, (&maker{}).make)
		require.NoError(t, err)
		require.False(t, did2)
		_, _, err = w.space().Commit(t.Context(), "muninn", []Change{{Op: domain.OpTemplate}})
		require.Equal(t, "invalid_request", refusal(t, err).Code)
		require.EqualValues(t, 1, state(t, w.space()).Head)
	})
}

// Somebody writes the first commit between the look at the space and the write: that one stays the first.
func TestBegin_AnotherWasFirst(t *testing.T) {
	w := newWorld(t, true)
	a, b := w.space(), w.space()
	between(w, func() { must(t, b, create("notes/a.md", "mine")) })
	done, err := Begin(t.Context(), a, domain.TemplateRef{ID: ids.New("tpl"), Version: 1}, steps, (&maker{}).make)
	require.NoError(t, err)
	require.False(t, done)
	require.EqualValues(t, 1, state(t, w.space()).Head)
}
