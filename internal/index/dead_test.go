package index

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/space"
	"github.com/stretchr/testify/require"
)

// A deleted user whose space still has its header, or has it again, is found by the walk: the removal is asked for once
// more, once a day, also when the header does not read or the key does not open. The worker itself removes nothing, and
// nobody else is named.
func TestWalk_ADeletedUserWhoStillHasTheHeader(t *testing.T) {
	for name, spoil := range map[string]func(w *world, header string){
		"as it was":                 func(*world, string) {},
		"the header does not read":  func(w *world, header string) { w.mem.objects[header] = []byte("{") },
		"the key service is away":   func(w *world, _ string) { w.keys.err = errAway },
		"the space has only this":   func(w *world, header string) { keepOnly(w, header) },
		"it was removed and undone": func(w *world, _ string) { require.NoError(w.t, w.copyOf().Walk(w.t.Context())) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.user() // somebody else
			w.commit(w.owner, put("note.md", []byte("text")))
			header := w.id(w.owner).Key(space.HeaderName)
			spoil(w, header)
			w.clock.Add(day)
			w.gone[w.owner] = true
			before := w.mem.under(w.id(w.owner).Key(""))
			worker := w.copyOf()
			_ = worker.Walk(t.Context())
			require.Equal(t, []string{w.owner}, w.again)
			require.Equal(t, before, w.mem.under(w.id(w.owner).Key("")), "that is for the service store")
			w.keys.err = nil // the space of somebody else needs it
			w.days(worker, 1)
			require.Equal(t, []string{w.owner, w.owner}, w.again)

			// The service store removed the header, and the message came.
			remove(w, w.owner)
			require.NoError(t, worker.Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
			require.NoError(t, worker.Look(t.Context()))
			require.Empty(t, w.mem.under(w.id(w.owner).Key("")))
		})
	}
}

func keepOnly(w *world, name string) {
	for _, k := range w.mem.under(w.id(w.owner).Key("")) {
		if k != name {
			delete(w.mem.objects, k)
		}
	}
}

// Whether the owner was deleted cannot be known: nothing is removed and nothing is asked for.
func TestWalk_TheTableIsAway(t *testing.T) {
	w := newWorld(t)
	w.commit(w.owner, put("note.md", []byte("text")))
	w.gone[w.owner] = true
	before := w.mem.under("")
	worker := w.copyOf()
	worker.Dead = func(context.Context, string) (bool, error) { return true, errAway }
	w.clock.Add(day)
	require.Error(t, worker.Walk(t.Context()))
	require.Empty(t, w.again)
	require.Equal(t, before, w.mem.under(""))
	worker = w.copyOf()
	worker.Again = func(context.Context, string) error { return errAway }
	w.clock.Add(day)
	require.ErrorIs(t, worker.Walk(t.Context()), errAway, "it comes again: the day is not done")
	w.clock.Add(2 * walkEvery)
	require.NoError(t, w.copyOf().Walk(t.Context()))
	require.Equal(t, []string{w.owner}, w.again)
}

// No object of a space goes whole, whatever is missing or fails, unless the table says that the owner is gone.
func TestNoSpaceGoesWithoutTheProof(t *testing.T) {
	for name, set := range map[string]func(w *world, worker *Worker){
		"nobody said it": func(*world, *Worker) {},
		"the table is away": func(_ *world, r *Worker) {
			r.Dead = func(context.Context, string) (bool, error) { return true, errAway }
		},
		"the table has no end": func(_ *world, r *Worker) {
			r.Dead = func(context.Context, string) (bool, error) { return false, context.DeadlineExceeded }
		},
	} {
		for _, headed := range []bool{true, false} {
			w := newWorld(t)
			w.commit(w.owner, put("note.md", []byte("text")))
			if !headed {
				remove(w, w.owner)
				w.gone[w.owner] = false
			}
			before := w.mem.under("")
			w.mem.hooks(func(op, key string) error {
				if op == "delete" {
					t.Errorf("%s, headed %v: %s was to be removed", name, headed, key)
					return errAway
				}
				return nil
			}, nil)
			worker := w.copyOf()
			set(w, worker)
			for range 4 {
				require.NoError(t, worker.Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
				_ = worker.Look(t.Context())
				_ = worker.Walk(t.Context())
				w.clock.Add(day + 1)
			}
			for _, k := range before {
				require.Contains(t, w.mem.under(""), k)
			}
			require.Empty(t, w.again)
		}
	}
}

// A removal of old commits is stopped, and the cache is emptied before the next day: the space is healthy, so it is not
// marked and nobody is told, and the old commits go although nobody writes to the space.
func TestWalk_StoppedAndTheCacheEmptied(t *testing.T) {
	w := newWorld(t)
	for range 4 {
		w.commit(w.owner, put("note-"+string(rune('a'+len(w.mem.under("")))), []byte("text")))
	}
	out := logs(t)
	worker := w.copyOf()
	stopped := errors.New("stopped")
	deletes := 0
	w.mem.hooks(func(op, key string) error {
		if op == "delete" && strings.Contains(key, "/log/") {
			if deletes++; deletes > 1 {
				return stopped
			}
		}
		return nil
	}, nil)
	for range 16 {
		w.clock.Add(day + 1)
		_ = worker.Walk(t.Context())
	}
	require.Greater(t, deletes, 1)
	left := len(w.mem.under(w.id(w.owner).Key("log/")))
	require.Equal(t, 3, left)
	w.mem.hooks(nil, nil)
	w.cache = newWorld(t).cache
	worker = w.copyOf()
	w.days(worker, 2)
	require.Len(t, w.mem.under(w.id(w.owner).Key("log/")), 1)
	require.Empty(t, w.queue.Sent(alertRaised))
	require.NotContains(t, out.String(), "muninn.index.space_damaged")
	require.Zero(t, worker.Damaged())
	w.whole(w.owner, true)
}

// A space that was marked as damaged is deleted: the mark and the alert go with it, also when the removal is stopped on
// the way, and so does the alert of a lost key.
func TestDeletedSpace_ThatWasMarked(t *testing.T) {
	w := newWorld(t)
	other := w.user()
	w.commit(w.owner, put("note.md", []byte("text")))
	worker := w.copyOf()
	for _, u := range []string{w.owner, other} {
		require.NoError(t, worker.damaged(t.Context(), u))
	}
	w.days(worker, 1)
	require.EqualValues(t, 2, worker.Damaged())
	header := w.id(w.owner).Key(space.HeaderName)
	kept := w.mem.objects[header]
	require.NoError(t, w.mem.Delete(t.Context(), header))
	w.days(worker, 1)
	require.Len(t, w.queue.Sent(alertRaised), 3)
	w.mem.objects[header] = kept

	remove(w, w.owner)
	require.NoError(t, worker.Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
	w.queue.SetDown(true)
	w.mem.hooks(func(op, _ string) error { return map[bool]error{true: errAway}[op == "delete"] }, nil)
	require.NoError(t, worker.Look(t.Context()))
	w.mem.hooks(nil, nil)
	w.queue.SetDown(false)
	w.clock.Add(day)
	require.NoError(t, worker.Look(t.Context()))
	w.days(worker, 1)
	require.EqualValues(t, 1, worker.Damaged(), "the other one")
	var cleared []string
	for _, m := range w.queue.Sent(alertCleared) {
		cleared = append(cleared, string(m.Data))
	}
	require.ElementsMatch(t, []string{`{"key":"muninn.space.damaged.` + w.owner + `"}`, `{"key":"muninn.space.not_opened.` + w.owner + `"}`}, cleared)
}
