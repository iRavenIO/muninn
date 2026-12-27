package store

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/stretchr/testify/require"
)

// own writes one of Muninn's own files, as the index service does.
func (w *world) own(base int, content string) {
	w.t.Helper()
	sp := w.space()
	change := space.Change{Op: domain.OpPut, Path: domain.SearchFile, Base: base, Body: strings.NewReader(content), Size: int64(len(content))}
	st, err := sp.State(w.t.Context())
	require.NoError(w.t, err)
	if f := st.At(domain.SearchFile); f != nil {
		change.Path, change.FileID = "", f.ID
	}
	_, _, err = sp.Commit(w.t.Context(), "muninn", []space.Change{change})
	require.NoError(w.t, err)
}

// Muninn's own files count neither in the bytes nor in the files of a space. A commit of these alone stands in the feed
// with its number and no change.
func TestOwnFiles_NotCountedListedEmpty(t *testing.T) {
	w := newWorld(t)
	w.file("a.md", 0, "one")
	before, err := w.space().State(t.Context())
	require.NoError(t, err)
	bytes, files := before.Bytes, before.Numbers().Files
	for i := range 3 {
		w.own(i, strings.Repeat("x", 100*(i+1)))
	}
	w.file("b.md", 0, "two")
	w.own(3, "y")
	st, err := w.space().State(t.Context())
	require.NoError(t, err)
	require.Equal(t, bytes+3, st.Bytes, "of five commits one added to what counts")
	require.Equal(t, files+1, st.Numbers().Files)
	require.Equal(t, 2, st.Counted())
	require.Equal(t, uint64(6), st.Head, "the newest number goes on counting")
	f, a := w.feed("")
	require.Equal(t, 200, a.status, "%s", a.body)
	require.Len(t, f.Commits, 6)
	for i, c := range f.Commits {
		require.Equal(t, uint64(i+1), c.Number)
		require.Equal(t, i == 0 || i == 4, len(c.Changes) == 1, "commit %d", c.Number)
		require.LessOrEqual(t, len(c.Changes), 1)
	}
}

// A reader that keeps the last number it was given is at the head after the index has written, and is not told that its
// commits are gone once a snapshot is made and the old ones are removed.
func TestChanges_LastNumberSurvivesCompaction(t *testing.T) {
	w := newWorld(t)
	w.file("a.md", 0, "one")
	w.own(0, "words")
	w.own(1, "vectors")
	f, a := w.feed("?after=1")
	require.Equal(t, 200, a.status, "%s", a.body)
	require.Len(t, f.Commits, 2)
	last := f.Commits[len(f.Commits)-1].Number
	require.Equal(t, f.Head, last)
	// A week for the snapshot, and another in which nothing is written.
	w.clock.Add(8 * 24 * time.Hour)
	did, err := w.space().SnapshotIfDue(t.Context(), w.clock.Now())
	require.NoError(t, err)
	require.True(t, did)
	w.clock.Add(8 * 24 * time.Hour)
	_, err = w.space().Compact(t.Context(), w.clock.Now())
	require.NoError(t, err)
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user})
	f, a = w.feed("?after=" + strconv.FormatUint(last, 10))
	require.Equal(t, 200, a.status, "%s", a.body)
	require.Empty(t, f.Commits)
	require.Equal(t, last, f.Head)
	_, a = w.feed("?after=0")
	require.Equal(t, 410, a.status, "the old commits are removed: %s", a.body)
}

// A commit of Muninn's own files ends a wait, so that the reader comes to the head.
func TestChanges_Wait_OwnCommit(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, "x")
	p := w.start(w.token, changesOf+"?after=1&wait=60")
	timer := w.tick()
	w.own(0, "index")
	timer <- time.Time{}
	require.Equal(t, []uint64{2}, numbers(t, w.answered(p)))
}
