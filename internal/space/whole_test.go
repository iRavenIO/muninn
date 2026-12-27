package space

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// A header that comes back after it was looked for and before anything was removed: the space has all it had. Only one
// that comes in the moment between the last look and the first removal finds something gone, and never a commit.
func TestRemoveSpace_TheHeaderComesBack(t *testing.T) {
	untouched := 0
	for step := 1; ; step++ {
		w := newWorld(t, true)
		sp := w.space()
		for n := range 5 {
			must(t, sp, create(fmt.Sprint(n), "x"))
		}
		header, all := w.mem.objects[w.key(HeaderName)], w.mem.under("")
		require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
		n, deleted, returned := 0, false, false
		w.mem.after = func(op, _ string) {
			if op == "delete" {
				deleted = true
			} else if n++; n == step && !deleted {
				returned = true
				w.mem.set(w.key(HeaderName), header)
			}
		}
		removed, done, err := w.copyOf().RemoveSpace(t.Context(), w.id, 1<<20)
		w.mem.after = nil
		if !returned {
			require.Greater(t, untouched, 2)
			return
		}
		require.ErrorIs(t, err, ErrSpaceThere, "after request %d", step)
		require.False(t, done)
		require.Len(t, w.has("log/"), 5, "after request %d", step)
		if removed == 0 {
			untouched++
			require.Equal(t, all, w.mem.under(""), "after request %d", step)
			require.EqualValues(t, 5, state(t, w.space()).Head)
		}
	}
}

// It is stopped, and the header comes back, while the removal runs: the commits go last and in their order, so the
// space never opens as an older one or as an empty one. It says that something is missing.
func TestRemoveSpace_TheLogGoesLast(t *testing.T) {
	for at := 1; ; at++ {
		w := newWorld(t, true)
		sp := w.space()
		for n := range 5 {
			must(t, sp, create(fmt.Sprint(n), "x"))
			if n == 2 {
				w.snapshot(t)
			}
		}
		before := state(t, w.space())
		require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
		ctx, stop := context.WithCancel(t.Context())
		n := 0
		w.mem.after = func(op, _ string) {
			if op == "delete" {
				if n++; n == at {
					stop()
				}
			}
		}
		_, _, _ = w.copyOf().RemoveSpace(ctx, w.id, 1<<20)
		stop()
		w.mem.after = nil
		if n < at {
			require.Equal(t, 5+1+5, n)
			return
		}
		if len(w.has("")) == 0 {
			continue
		}
		st, err := w.space().State(t.Context())
		if err == nil {
			require.Equal(t, before, st, "%d objects were gone", at)
		} else {
			require.ErrorIs(t, err, ErrLog, "%d objects were gone", at)
		}
	}
}

// With one snapshot and the whole log: the snapshot is compared with the log before a commit goes.
func TestCompact_TheFirstSnapshotThatDiffers(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	must(t, sp, create("a", "1"))
	must(t, sp, create("b", "1"))
	st := state(t, sp)
	f := st.Files[st.ByPath["b"]]
	was := f.Path
	f.Path = "c"
	b, err := encodeSnapshot(st)
	f.Path = was
	require.NoError(t, err)
	w.plant(t, SnapName(2), b)
	before := w.has("")
	w.clock.Add(30 * day)
	c, err := w.space().Compact(t.Context(), w.clock.Now())
	require.Equal(t, before, w.has(""), "either can still be read")
	require.Error(t, err)
	require.Equal(t, Compacted{}, c)
}

// One that is right goes on as before.
func TestCompact_TheFirstSnapshot(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	for n := range 4 {
		must(t, sp, create(fmt.Sprint(n), "1"))
	}
	w.snapshot(t)
	before := state(t, w.space())
	w.clock.Add(30 * day)
	require.Equal(t, Compacted{Log: 3}, w.compact(t))
	require.Equal(t, before, state(t, w.space()))
	require.Equal(t, Compacted{}, w.compact(t), "there is nothing more")
}

// When a user's header is lost, no new key is made over what is there: nothing is written, whichever part is left.
func TestCreate_NotOverRemains(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		must(t, w.space(), create("a", "1"))
		w.snapshot(t)
		header := w.mem.objects[w.key(HeaderName)]
		require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
		all := map[string][]byte{}
		for _, k := range w.mem.under("") {
			all[k] = w.mem.objects[k]
		}
		require.Len(t, all, 3)
		for only := range all {
			w.mem.objects = map[string][]byte{only: all[only]}
			sealed := len(w.keys.m)
			_, err := w.creator().Create(t.Context(), w.id)
			require.Error(t, err)
			var e *errs.Error
			require.True(t, errors.As(err, &e))
			require.Equal(t, "space_not_opened", e.Code)
			require.Equal(t, []string{only}, w.mem.under(""))
			require.Len(t, w.keys.m, sealed, "no key was made")
		}
		// The header was given back: the space is as it was.
		w.mem.objects = all
		w.mem.set(w.key(HeaderName), header)
		require.EqualValues(t, 1, state(t, w.space()).Head)
	})
}

// A store that does not say what is there gets no key either.
func TestCreate_WhenTheListingFails(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		w.id = userID(t)
		before := w.mem.under("")
		w.mem.meet = func(op, _ string) fault { return map[bool]fault{true: broken}[op == "list"] }
		_, err := w.creator().Create(t.Context(), w.id)
		require.Error(t, err)
		require.Equal(t, before, w.mem.under(""))
		w.mem.meet = nil
		_, err = w.creator().Create(t.Context(), w.id)
		require.NoError(t, err)
	})
}

// Many make a new space at once, and each writes into it as soon as it has it: one key, and no fault.
func TestCreate_AtOnceMakesOneKey(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		w.id = userID(t)
		var both sync.WaitGroup
		headers, failed := make([]Header, 8), make([]error, 8)
		for i := range headers {
			c, s := w.creator(), w.copyOf()
			both.Go(func() {
				// The clock of this world jumps while a lock is waited for, so a wait can end at once: then again.
				for range 200 {
					if headers[i], failed[i] = c.Create(t.Context(), w.id); failed[i] == nil {
						_, _, failed[i] = s.Space(w.id, headers[i]).Commit(t.Context(), "user", []Change{create(fmt.Sprint(i), "1")})
					}
					if !errs.Is(failed[i], "cache_unavailable") {
						return
					}
				}
			})
		}
		both.Wait()
		for i, err := range failed {
			require.NoError(t, err, i)
			require.Equal(t, headers[0], headers[i])
		}
		w.header = headers[0]
		require.Len(t, state(t, w.space()).Files, 8)
	})
}

// The one order that matters: another makes the space and writes between the look for the header and the listing.
func TestCreate_AnotherMadeItMeanwhile(t *testing.T) {
	w := newWorld(t, true)
	w.id = userID(t)
	var made Header
	w.mem.after = func(op, _ string) {
		if op != "get" {
			return
		}
		w.mem.after = nil
		var err error
		made, err = w.creator().Create(t.Context(), w.id)
		require.NoError(t, err)
		w.header = made
		must(t, w.space(), create("a", "1"))
	}
	h, err := w.creator().Create(t.Context(), w.id)
	require.NoError(t, err)
	require.Equal(t, made, h)
	b, err := json.Marshal(made)
	require.NoError(t, err)
	require.JSONEq(t, string(w.mem.objects[w.key(HeaderName)]), string(b))
	require.WithinDuration(t, w.clock.Now(), w.mem.made[w.key(HeaderName)], time.Minute)
}
