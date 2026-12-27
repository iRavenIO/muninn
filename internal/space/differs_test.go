package space

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// The cache is emptied and a compaction is stopped at any of its removals, in a quiet space and in a busy one: the space
// is healthy, what is in the store shows it, and the next pass ends the work.
func TestCompact_StoppedAndForgotten(t *testing.T) {
	for _, quiet := range []bool{true, false} {
		for step := 1; ; step++ {
			require.Less(t, step, 30)
			w := newWorld(t, true)
			sp := w.space()
			for n := range 9 {
				must(t, sp, create(fmt.Sprint(n), "1"))
				if n%2 == 1 {
					w.snapshot(t)
				}
			}
			if quiet {
				w.snapshot(t)
			}
			w.clock.Add(8 * day)
			before := state(t, w.space())
			ctx, stop := context.WithCancel(t.Context())
			n := 0
			w.mem.after = func(op, _ string) {
				if op == "delete" {
					if n++; n == step {
						stop()
					}
				}
			}
			_, err := w.space().Compact(ctx, w.clock.Now())
			stop()
			w.mem.after = nil
			w.cacheFor = newWorld(t, true).cache
			left, again := w.space().Compact(t.Context(), w.clock.Now())
			require.NoError(t, again, "quiet %v, stopped after %d", quiet, step)
			require.Equal(t, before, state(t, w.space()))
			if quiet {
				require.Equal(t, []string{SnapName(9)}, w.has("snap/"))
				require.Equal(t, []string{LogName(9)}, w.has("log/"))
			} else {
				require.Equal(t, []string{SnapName(6), SnapName(8)}, w.has("snap/"))
				require.Equal(t, []string{LogName(7), LogName(8), LogName(9)}, w.has("log/"))
			}
			if n < step {
				require.NoError(t, err)
				require.Equal(t, Compacted{}, left)
				require.Greater(t, step, 7)
				break
			}
		}
	}
}

// What is left of a compaction that was stopped is looked at all the same: a commit in it that cannot be read, or that is
// missing in the middle, is damage that the store itself shows, and nothing more goes.
func TestCompact_StoppedAndThenDamaged(t *testing.T) {
	for name, spoil := range map[string]func(w *world){
		"it does not read":         func(w *world) { w.mem.objects[w.key(LogName(4))][20] ^= 1 },
		"it is another":            func(w *world) { w.mem.objects[w.key(LogName(4))] = w.mem.objects[w.key(LogName(5))] },
		"it is missing":            func(w *world) { delete(w.mem.objects, w.key(LogName(4))) },
		"an old snapshot is there": func(w *world) { w.mem.objects[w.key(SnapName(1))] = []byte("no snapshot") },
	} {
		w := newWorld(t, true)
		for n := range 6 {
			must(t, w.space(), create(fmt.Sprint(n), "1"))
		}
		w.snapshot(t)
		w.clock.Add(8 * day)
		for n := range 2 { // as far as a pass came
			delete(w.mem.objects, w.key(LogName(uint64(n+1))))
		}
		spoil(w)
		before := w.has("")
		_, err := w.space().Compact(t.Context(), w.clock.Now())
		require.ErrorIs(t, err, ErrDiffers, name)
		require.Equal(t, before, w.has(""), name)
	}
}

// The listing is looked through too: a header that is in it ends the count, though the first look did not find it.
func TestRemains_TheHeaderIsInTheListing(t *testing.T) {
	w := newWorld(t, true)
	for n := range 3 {
		must(t, w.space(), create(fmt.Sprint(n), "x"))
	}
	header := w.mem.objects[w.key(HeaderName)]
	require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
	n, err := w.copyOf().Remains(t.Context(), w.id)
	require.NoError(t, err)
	require.Equal(t, 6, n)
	looks := 0
	w.mem.after = func(string, string) {
		if looks++; looks == 2 { // a reading and a listing are the first look
			w.mem.set(w.key(HeaderName), header)
		}
	}
	_, err = w.copyOf().Remains(t.Context(), w.id)
	require.ErrorIs(t, err, ErrSpaceThere)
}

// blind is a store that does not find an object when it is asked for by its name, and has it in the longer listings.
type blind struct {
	Store
	name string
}

func (b blind) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == b.name {
		return nil, errs.New("not_found")
	}
	return b.Store.Get(ctx, key)
}

func (b blind) List(ctx context.Context, prefix, after string) ([]blob.Object, error) {
	if prefix == b.name {
		return nil, nil
	}
	return b.Store.List(ctx, prefix, after)
}

// The header itself is never removed: one that came back is met in the last listing at the latest.
func TestRemoveSpace_TheHeaderItselfStays(t *testing.T) {
	w := newWorld(t, true)
	must(t, w.space(), create("a", "x"))
	header := w.mem.objects[w.key(HeaderName)]
	require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
	w.mem.after = func(op, _ string) {
		if op == "delete" {
			w.mem.after = nil
			w.mem.set(w.key(HeaderName), header)
		}
	}
	s := w.copyOf()
	s.Objects = blind{s.Objects, w.key(HeaderName)}
	_, _, err := s.RemoveSpace(t.Context(), w.id, 1000)
	require.ErrorIs(t, err, ErrSpaceThere)
	require.Contains(t, w.has(""), HeaderName)
}

// A wrong first snapshot does not become the truth because the space went on from it: what was there before stays, in a
// busy space too, and however many right snapshots follow.
func TestCompact_AWrongFirstSnapshotStaysFound(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	must(t, sp, create("a", "1"))
	st := state(t, sp)
	f := st.Files[st.ByPath["a"]]
	f.Path = "c"
	b, err := encodeSnapshot(st)
	f.Path = "a"
	require.NoError(t, err)
	w.plant(t, SnapName(1), b)
	for n := range 4 {
		must(t, w.space(), create(fmt.Sprint(n), "1")) // each from the wrong snapshot
		w.snapshot(t)
		w.clock.Add(8 * day)
		before := w.has("")
		_, err := w.space().Compact(t.Context(), w.clock.Now())
		require.ErrorIs(t, err, ErrDiffers)
		require.Equal(t, before, w.has(""))
		must(t, w.space(), create(fmt.Sprint("busy", n), "1"))
		_, err = w.space().Compact(t.Context(), w.clock.Now())
		require.ErrorIs(t, err, ErrDiffers)
		require.Subset(t, w.has(""), before)
	}
}

// A commit that is damaged after a snapshot was made of it: told as that, and nothing goes.
func TestCompact_ADamagedOldCommit(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	for n := range 4 {
		must(t, sp, create(fmt.Sprint(n), "1"))
	}
	w.snapshot(t)
	w.mem.objects[w.key(LogName(2))][20] ^= 1
	before := w.has("")
	w.clock.Add(8 * day)
	_, err := w.space().Compact(t.Context(), w.clock.Now())
	require.ErrorIs(t, err, ErrDiffers)
	require.Equal(t, before, w.has(""))
	require.Len(t, state(t, w.space()).Files, 4, "the space itself is used as before")
	// A store that fails is no damage.
	w.mem.meet = func(op, _ string) fault { return map[bool]fault{true: broken}[op == "get"] }
	_, err = w.space().Compact(t.Context(), w.clock.Now())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrDiffers)
}
