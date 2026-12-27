package space

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// appending stands in for the run of an sql step: the file with the statements after it, unless it has them.
func appending(_ context.Context, s domain.Step, body io.Reader, _ int64) (*Made, error) {
	b, err := io.ReadAll(body)
	if err != nil || strings.Contains(string(b), s.Statements[0]) {
		return nil, err
	}
	out := string(b) + "+" + s.Statements[0]
	return &Made{Kind: domain.KindTable, Body: func() io.Reader { return strings.NewReader(out) }, Size: int64(len(out)), Close: func() {}}, nil
}

var next = []domain.Step{
	{Step: domain.StepSQL, Path: "data/main.db", Statements: []string{"ALTER TABLE c ADD phone"}, Unless: "x"},
	{Step: domain.StepSQL, Path: "data/main.db", Statements: []string{"ALTER TABLE c ADD city"}, Unless: "x"},
	{Step: domain.StepSQL, Path: "data/gone.db", Statements: []string{"ALTER TABLE c ADD x"}, Unless: "x"},
	{Step: domain.StepMove, From: "notes", To: "papers"},
	{Step: domain.StepNote, Path: "new.md", Text: "new"},
}

func versioned(t *testing.T, w *world) (string, *maker) {
	id, m := ids.New("tpl"), &maker{}
	_, err := Migrate(t.Context(), w.space(), domain.TemplateRef{ID: id, Version: 1}, steps, m.make)
	require.NoError(t, err)
	return id, m
}

func checkNext(t *testing.T, w *world, id string) {
	t.Helper()
	sp := w.space()
	st := state(t, sp)
	require.Equal(t, domain.TemplateRef{ID: id, Version: 2}, st.Template)
	require.Equal(t, []string{"data/main.db", "docs.vec/collection.json", "inbox/.keep", "new.md", "papers/a.md"}, pathsOf(st))
	f := st.At("data/main.db")
	require.Len(t, f.Versions, 2, "the version before is kept")
	require.Equal(t, "one;two", content(t, sp, f.Versions[0].Object))
	require.Equal(t, "one;two+ALTER TABLE c ADD phone+ALTER TABLE c ADD city", content(t, sp, f.Versions[1].Object))
	require.Equal(t, "see [[b]] #tag", content(t, sp, st.At("papers/a.md").Versions[0].Object))
}

func TestMigrate_Twice_ChangesNothing(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		id, m := versioned(t, w)
		to := domain.TemplateRef{ID: id, Version: 2}
		done, err := Migrate(t.Context(), w.space(), to, next, m.make, appending)
		require.NoError(t, err)
		require.True(t, done)
		checkNext(t, w, id)
		head := state(t, w.space()).Head
		done, err = Migrate(t.Context(), w.space(), to, next, m.make, appending)
		require.NoError(t, err)
		require.False(t, done)
		require.Equal(t, head, state(t, w.space()).Head)
		// The steps themselves change nothing where their result is there, also as a later version.
		done, err = Migrate(t.Context(), w.space(), domain.TemplateRef{ID: id, Version: 3}, next, m.make, appending)
		require.NoError(t, err)
		require.True(t, done, "the version is recorded")
		st := state(t, w.space())
		require.Len(t, st.At("data/main.db").Versions, 2)
		require.Len(t, st.Files, 5)
		require.Zero(t, m.open.Load())
	})
}

// Every write of the object store fails in turn: the space is then as it was before, or wholly in the new version.
func TestMigrate_OneCommit_AllOrNothing(t *testing.T) {
	for _, conditional := range []bool{true, false} {
		for _, how := range []fault{broken, lost} {
			for at := 1; ; at++ {
				w := newWorld(t, conditional)
				id, m := versioned(t, w)
				writes := 0
				w.mem.meet = func(op, _ string) fault {
					if op != "put" && op != "create" {
						return fine
					}
					if writes++; writes == at {
						return how
					}
					return fine
				}
				to := domain.TemplateRef{ID: id, Version: 2}
				_, err := Migrate(t.Context(), w.space(), to, next, m.make, appending)
				w.mem.meet = nil
				st := state(t, w.space())
				switch st.Template.Version {
				case 1:
					require.Error(t, err)
					require.Equal(t, []string{"data/main.db", "docs.vec/collection.json", "inbox/.keep", "notes/a.md"}, pathsOf(st))
					require.Len(t, st.At("data/main.db").Versions, 1)
					_, err = Migrate(t.Context(), w.space(), to, next, m.make, appending)
					require.NoError(t, err, "the next time does it, write %d", at)
				case 2:
				default:
					t.Fatal("no such version")
				}
				checkNext(t, w, id)
				require.Zero(t, m.open.Load())
				if writes < at {
					break
				}
			}
		}
	}
}

// The user writes the table while it is altered: the commit is refused, and the version is run again on what they wrote.
func TestOpen_UserWroteMeanwhile_Retries(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		id, m := versioned(t, w)
		calls := 0
		meanwhile := func(ctx context.Context, s domain.Step, body io.Reader, size int64) (*Made, error) {
			made, err := appending(ctx, s, body, size)
			if calls++; calls == 1 {
				sp := w.space()
				f := state(t, sp).At("data/main.db")
				_, _, e := sp.Commit(ctx, "user:"+ids.New("usr"), []Change{{Op: domain.OpPut, FileID: f.ID, Kind: f.Kind,
					Base: f.Newest(), Body: strings.NewReader("mine"), Size: 4}})
				require.NoError(t, e)
			}
			return made, err
		}
		done, err := Migrate(t.Context(), w.space(), domain.TemplateRef{ID: id, Version: 2}, next, m.make, meanwhile)
		require.NoError(t, err)
		require.True(t, done)
		sp := w.space()
		f := state(t, sp).At("data/main.db")
		require.Len(t, f.Versions, 3)
		require.Equal(t, "mine+ALTER TABLE c ADD phone+ALTER TABLE c ADD city", content(t, sp, f.Versions[2].Object))
	})
}

// The user renames a file while the version is planned: the move does not write over the name they gave it.
func TestOpen_UserRenamedMeanwhile_Kept(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		id, m := versioned(t, w)
		sp := w.space()
		_, made, err := sp.Commit(t.Context(), "user", []Change{{Op: domain.OpPut, Path: "old/a.md", Body: strings.NewReader("a"), Size: 1}})
		require.NoError(t, err)
		steps := []domain.Step{{Step: domain.StepMove, From: "old/a.md", To: "new/a.md"},
			{Step: domain.StepSQL, Path: "data/main.db", Unless: "SELECT 0 WHERE 0", Statements: []string{"ALTER TABLE c ADD phone"}}}
		renamed := false
		meanwhile := func(ctx context.Context, s domain.Step, body io.Reader, size int64) (*Made, error) {
			if !renamed {
				renamed = true
				_, _, e := w.space().Commit(ctx, "user", []Change{{Op: domain.OpMove, FileID: made[0].File, Path: "mine.md", Base: 1}})
				require.NoError(t, e)
			}
			return appending(ctx, s, body, size)
		}
		done, err := Migrate(t.Context(), w.space(), domain.TemplateRef{ID: id, Version: 2}, steps, m.make, meanwhile)
		require.NoError(t, err)
		require.True(t, done)
		st := state(t, w.space())
		require.NotNil(t, st.At("mine.md"), "the user's name stays")
		require.Nil(t, st.At("new/a.md"))
	})
}
