package space

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/stretchr/testify/require"
)

const day = 24 * time.Hour

var keep = Policy{KeepFor: 90 * day, KeepCount: 3, TrashFor: 30 * day}

// writes is what a commit's write is, with and without conditional writes.
func writes(op string) bool { return op == "create" || op == "put" }

func numbers(t *testing.T, sp *Space, file string) []int {
	t.Helper()
	var out []int
	for _, v := range state(t, sp).Files[file].Versions {
		if !v.Removed {
			out = append(out, v.N)
		}
	}
	return out
}

func retain(t *testing.T, sp *Space) Retained {
	t.Helper()
	r, err := sp.Retain(t.Context(), keep)
	require.NoError(t, err)
	return r
}

func TestRetention_KeepDaysAndCount(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		f := must(t, sp, create("a", "1"))[0].File
		for v := 1; v <= 5; v++ {
			must(t, sp, update(f, v, string(rune('1'+v))))
		}
		require.Equal(t, Retained{}, retain(t, sp), "young versions stay, however many")
		w.clock.Add(91 * day)
		must(t, sp, update(f, 6, "7"))
		require.Equal(t, Retained{Dropped: 4}, retain(t, sp))
		require.Equal(t, []int{5, 6, 7}, numbers(t, sp, f), "the newest three, whatever their age")
		require.Len(t, w.mem.under(w.key("v/")), 3)
		require.Equal(t, Retained{}, retain(t, sp), "a second pass finds nothing")

		// A restored version names the object of an old one: that object stays when the old version goes.
		old := on(domain.OpRestore, f, 7)
		old.Version = 5
		must(t, sp, old)
		object := state(t, sp).Files[f].Versions[4].Object
		w.clock.Add(91 * day)
		require.Equal(t, 1, retain(t, sp).Dropped)
		require.Equal(t, []int{6, 7, 8}, numbers(t, sp, f))
		require.Contains(t, w.mem.under(w.key("v/")), w.key(object))
		require.Equal(t, "5", content(t, sp, object))
	})
}

func TestTrash_PurgedAfterDays(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		r := must(t, sp, create("a", "1"), create("b", "2"), create("c", "3"))
		must(t, sp, on(domain.OpDelete, r[0].File, 1))
		w.clock.Add(10 * day)
		must(t, sp, on(domain.OpDelete, r[1].File, 1))
		w.clock.Add(20*day - time.Second)
		require.Equal(t, Retained{}, retain(t, sp))
		w.clock.Add(time.Second)
		require.Equal(t, Retained{Purged: 1}, retain(t, sp))
		st := state(t, sp)
		require.NotContains(t, st.Files, r[0].File)
		require.Contains(t, st.Files, r[1].File)
		require.Len(t, w.mem.under(w.key("v/")), 2)
		require.Empty(t, w.mem.under(w.key("v/"+r[0].File)))
	})
}

// A pass that stops at any point leaves nothing that is named missing, and the next one ends it.
func TestRetention_StopsAnywhere(t *testing.T) {
	for _, after := range []int{0, 1, 2} {
		w := newWorld(t, true)
		sp := w.space()
		var gone []string
		for _, p := range []string{"a", "b"} {
			gone = append(gone, must(t, sp, create(p, p))[0].File)
		}
		for _, f := range gone {
			must(t, sp, on(domain.OpDelete, f, 1))
		}
		w.clock.Add(31 * day)
		ctx, stop := context.WithCancel(t.Context())
		deletes := 0
		w.mem.after = func(op, _ string) {
			if op == "delete" {
				deletes++
			}
			if (after == 0 && writes(op)) || (after > 0 && deletes == after) {
				stop()
			}
		}
		_, _ = sp.Retain(ctx, keep)
		stop()
		w.mem.after = nil
		w.clock.Add(2 * time.Hour)
		_, err := w.space().Retain(t.Context(), keep)
		require.NoError(t, err)
		require.Empty(t, w.mem.under(w.key("v/")), "after %d", after)
		require.Empty(t, state(t, sp).Files)
	}
}

func TestRetention_OneCopyAtATime(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	f := must(t, sp, create("a", "1"))[0].File
	must(t, sp, on(domain.OpDelete, f, 1))
	w.clock.Add(31 * day)
	var inside Retained
	var once bool
	w.mem.after = func(op, _ string) {
		if writes(op) && !once {
			once = true
			var err error
			inside, err = w.space().Retain(context.Background(), keep)
			require.NoError(t, err)
		}
	}
	require.Equal(t, Retained{Purged: 1}, retain(t, sp))
	require.True(t, once)
	require.Equal(t, Retained{Busy: true}, inside, "the second copy leaves the space alone")
	require.Equal(t, Retained{}, retain(t, sp), "and the lock was given back")
}

// A file restored between the decision to purge it and the commit stays.
func TestTrash_RestoredMeanwhile_Stays(t *testing.T) {
	bothKinds(t, func(t *testing.T, w *world) {
		sp := w.space()
		f := must(t, sp, create("a", "1"))[0].File
		must(t, sp, on(domain.OpDelete, f, 1))
		w.clock.Add(31 * day)
		// The pass has read the state and not yet written.
		var once sync.Once
		w.mem.after = func(op, key string) {
			if strings.Contains(key, "/log/") && !writes(op) {
				once.Do(func() {
					w.mem.after = nil
					must(t, w.space(), on(domain.OpRestore, f, 1))
				})
			}
		}
		_, err := sp.Retain(t.Context(), keep)
		require.Error(t, err)
		require.Equal(t, "version_conflict", refusal(t, err).Code)
		require.Equal(t, "1", content(t, sp, state(t, w.space()).Files[f].Versions[0].Object))
	})
}
