package space

import (
	"errors"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// commit is Commit with options, by the user.
func commit(t *testing.T, sp *Space, changes []Change, opts ...Option) (uint64, []domain.Result, error) {
	t.Helper()
	return sp.Commit(t.Context(), "user", changes, opts...)
}

// A file in a collection is written by what looks after collections, whatever the change and however it is named.
func TestCommit_FilesOfACollection_AreNotACallers(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	_, r, err := commit(t, sp, []Change{create("a.vec/one", "1"), create("a.vec/two", "2")}, InCollections)
	require.NoError(t, err)
	one, two := r[0].File, r[1].File
	_, _, err = commit(t, sp, []Change{on(domain.OpDelete, two, 1)}, InCollections)
	require.NoError(t, err)
	plain := must(t, sp, create("plain", "p"))[0].File
	moved := on(domain.OpMove, one, 1)
	moved.Path = "out"
	into := on(domain.OpMove, plain, 1)
	into.Path = "a.vec/plain"
	before, objects := state(t, sp).Head, w.mem.under("")
	for name, c := range map[string]Change{
		"a new file": create("a.vec/three", "3"), "in capitals": create("a.VEC/three", "3"),
		"a new version": update(one, 1, "x"), "delete": on(domain.OpDelete, one, 1), "purge": on(domain.OpPurge, one, 1),
		"move out": moved, "move in": into, "from the trash": on(domain.OpRestore, two, 1), "purge from the trash": on(domain.OpPurge, two, 1),
	} {
		_, _, err := commit(t, sp, []Change{c})
		e := refusal(t, err)
		require.Equal(t, "path_invalid inside_collection", e.Code+" "+e.Details["reason"].(string), name)
	}
	require.Equal(t, before, state(t, sp).Head)
	require.Equal(t, objects, w.mem.under(""), "an object was left")

	// The right to a collection is none to what is Muninn's own.
	_, _, err = commit(t, sp, []Change{create(".muninn/search.vec/x", "x")}, InCollections)
	require.Equal(t, "reserved", refusal(t, err).Details["reason"])
}

// A commit that takes away goes past the size of the space by what it says, and by no byte more.
func TestCommit_TakingAway_IsBounded(t *testing.T) {
	w := newWorld(t, true)
	w.limits = Limits{SpaceBytes: 4, FileBytes: 100}
	sp := w.space()
	must(t, sp, create("a", "1234"))
	_, _, err := commit(t, sp, []Change{create("b", "123456")}, TakingAway(5))
	require.Equal(t, "space_full", refusal(t, err).Code)
	_, _, err = commit(t, sp, []Change{create("b", "12345")}, TakingAway(5))
	require.NoError(t, err)
	_, _, err = commit(t, sp, []Change{create("c", "1")}, TakingAway(0))
	require.Equal(t, "space_full", refusal(t, err).Code)
}

// While is asked of the state that the commit follows, also when others wrote in between.
func TestCommit_While_HoldsWhereTheCommitStands(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp, other := w.space(), w.space()
		must(t, sp, create("a", "1"))
		no := errors.New("no more")
		one := func(st *domain.State) error {
			if len(st.Files) != 1 {
				return no
			}
			return nil
		}
		// Another writer comes after the bytes are stored and before the commit is.
		between(w, func() { must(t, other, create("b", "2")) })
		_, _, err := commit(t, sp, []Change{create("c", "3")}, While(one))
		require.ErrorIs(t, err, no)
		st := state(t, w.space())
		require.Nil(t, st.At("c"))
		require.Len(t, w.mem.under(w.key("v/")), 2, "the bytes of the refused write are left")

		// Refused before a byte is stored.
		_, _, err = commit(t, sp, []Change{create("c", "3")}, While(one))
		require.ErrorIs(t, err, no)
		require.Equal(t, uint64(2), state(t, w.space()).Head)
	})
}

func TestIdempotentAs_ToldByWhatWasAsked(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	n, r, found, err := sp.Repeated(t.Context(), "user", "k", "asked")
	require.NoError(t, err)
	require.False(t, found)
	require.Zero(t, n)
	require.Empty(t, r)

	first, made, err := commit(t, sp, []Change{create("a", "one")}, IdempotentAs("k", "asked"))
	require.NoError(t, err)
	// The bytes are others, and so is the path; what was asked is the same.
	n, again, err := commit(t, w.space(), []Change{create("b", "two")}, IdempotentAs("k", "asked"))
	require.NoError(t, err)
	require.Equal(t, first, n)
	require.Equal(t, made, again)
	_, _, err = commit(t, sp, []Change{create("a", "one")}, IdempotentAs("k", "another"))
	require.Equal(t, "idempotency_conflict", refusal(t, err).Code)

	n, again, found, err = w.space().Repeated(t.Context(), "user", "k", "asked")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, first, n)
	require.Equal(t, made, again)
	_, _, _, err = sp.Repeated(t.Context(), "user", "k", "another")
	require.True(t, errs.Is(err, "idempotency_conflict"))
	// A key is its author's.
	_, _, found, err = sp.Repeated(t.Context(), "key:key_01jgf4y8m1c5v7x9z2b4d6f8h0", "k", "asked")
	require.NoError(t, err)
	require.False(t, found)
}
