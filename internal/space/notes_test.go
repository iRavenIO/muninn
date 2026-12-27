package space

import (
	"io"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/notes"
	"github.com/stretchr/testify/require"
)

// A body streams: only a note is held, and no more of it than is parsed.
func TestUpload_OnlyANoteIsHeld(t *testing.T) {
	w := newWorld(t, true)
	held := func(note bool, size int) (int, bool) {
		wr := &write{sp: w.space()}
		m := wr.meter(Change{Body: strings.NewReader(strings.Repeat("x", size))}, note)
		_, err := io.Copy(io.Discard, m)
		require.NoError(t, err)
		return cap(m.text), m.long
	}
	n, long := held(false, 1<<20)
	require.Zero(t, n)
	require.False(t, long)
	n, long = held(true, 1<<10)
	require.GreaterOrEqual(t, n, 1<<10)
	require.False(t, long)
	n, long = held(true, notes.MaxNote+1)
	require.Zero(t, n, "what will not be parsed is let go")
	require.True(t, long)
}

func TestCommit_WhatANoteSaysStandsInTheCommit(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		res := must(t, sp, create("n.md", "---\nk: v\n---\n[[later]] #t"), create("plain.txt", "[[no]] #no"))
		st := state(t, sp)
		f := st.Files[res[0].File]
		require.Equal(t, []domain.Ref{{How: domain.RefLink, Name: "later"}}, f.Refs)
		require.Equal(t, []string{"t"}, f.Tags)
		require.Equal(t, map[string]string{"k": "v"}, f.Front)
		require.Empty(t, st.Files[res[1].File].Refs)
		require.Empty(t, st.Files[res[1].File].Tags)

		later := must(t, sp, create("x/later.md", "here"))
		st = state(t, sp)
		require.Equal(t, later[0].File, st.Files[res[0].File].Refs[0].To)
		// Another copy, from the log and from a snapshot, has the same.
		require.Equal(t, st.Files, state(t, w.space()).Files)
		_, err := sp.WriteSnapshot(t.Context())
		require.NoError(t, err)
		require.Equal(t, st.Files, state(t, w.space()).Files)
	})
}

// An older version that comes back says what its own text says.
func TestRestore_ANoteIsReadAgain(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		res := must(t, sp, create("a.md", ""), create("b.md", ""), create("x.bin", "x"))
		a, b, x := res[0].File, res[1].File, res[2].File
		stated := []domain.Ref{{How: domain.RefStated, To: x}}
		old := create("n.md", "---\nk: old\n---\n[[a]] #old")
		old.StatedRefs = []domain.Ref{{How: domain.RefStated, To: b}}
		n := must(t, sp, old)[0].File
		newer := update(n, 1, "---\nk: new\n---\n[[b]] #new")
		newer.StatedRefs = stated
		must(t, sp, newer)
		must(t, sp, update(n, 2, "nothing is said here"))
		v3 := update(n, 3, "[[b]] #new")
		v3.StatedRefs = stated
		must(t, sp, v3)

		restore := func(base, version int) *domain.File {
			c := on(domain.OpRestore, n, base)
			c.Version = version
			must(t, sp, c)
			return state(t, sp).Files[n]
		}
		f := restore(4, 1)
		// The stated references are those the file had when it was restored: they are not known per version.
		require.Equal(t, []domain.Ref{{How: domain.RefLink, Name: "a", To: a}, {How: domain.RefStated, To: x}}, f.Refs)
		require.Equal(t, []string{"old"}, f.Tags)
		require.Equal(t, map[string]string{"k": "old"}, f.Front)
		require.NotContains(t, state(t, sp).Backlinks(b), n)

		f = restore(5, 3) // the text without links
		require.Equal(t, stated, f.Refs)
		require.Empty(t, f.Tags)
		require.Empty(t, f.Front)
		require.Empty(t, state(t, sp).Backlinks(a))
		require.Equal(t, state(t, sp).Files, state(t, w.space()).Files)

		// A file that is no note keeps what it has.
		bin := create("y.bin", "[[a]]")
		bin.StatedRefs = []domain.Ref{{How: domain.RefStated, To: a}}
		y := must(t, sp, bin)[0].File
		must(t, sp, update(y, 1, "[[b]]"))
		c := on(domain.OpRestore, y, 2)
		c.Version = 1
		must(t, sp, c)
		require.Empty(t, state(t, sp).Files[y].Refs)

		// Out of the trash without a version, nothing is read or changed.
		must(t, sp, on(domain.OpDelete, n, 6))
		must(t, sp, on(domain.OpRestore, n, 6))
		require.Equal(t, stated, state(t, sp).Files[n].Refs)
	})
}

func TestRestore_PastTheBoundOfANote(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	n := must(t, sp, create("n.md", "[[a]] "+strings.Repeat("y", notes.MaxNote)))[0].File
	must(t, sp, update(n, 1, "[[a]] #t"))
	c := on(domain.OpRestore, n, 2)
	c.Version = 1
	must(t, sp, c)
	f := state(t, sp).Files[n]
	require.Equal(t, []string{notes.UnreadBody}, f.Unread)
	require.Empty(t, f.Refs)
	require.Empty(t, f.Tags)
}

// Without its old text there is no restore: what it says could not be told.
func TestRestore_AnOldBodyThatCannotBeRead_Fails(t *testing.T) {
	for name, spoil := range map[string]func(w *world, key string){
		"gone":    func(w *world, key string) { delete(w.mem.objects, key) },
		"damaged": func(w *world, key string) { b := w.mem.objects[key]; b[len(b)-1] ^= 1 },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, true)
			sp := w.space()
			n := must(t, sp, create("n.md", "[[a]]"))[0].File
			must(t, sp, update(n, 1, "[[b]]"))
			before := state(t, sp)
			spoil(w, w.key(before.Files[n].Versions[0].Object))
			c := on(domain.OpRestore, n, 2)
			c.Version = 1
			_, _, err := sp.Commit(t.Context(), "user", []Change{c})
			require.Error(t, err)
			require.Equal(t, before.Head, state(t, w.space()).Head)
		})
	}
}
