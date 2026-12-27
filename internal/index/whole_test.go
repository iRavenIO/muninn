package index

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/space"
	"github.com/stretchr/testify/require"
)

const alertRaised, alertCleared = "odin.muninn.alert.raised", "odin.muninn.alert.cleared"

// An old commit that is damaged, and a snapshot that says something else than the log: nothing of that space goes, it
// is told once, it is not looked at every hour, and the other spaces have their work done.
func TestWalk_ASpaceThatDoesNotAgree(t *testing.T) {
	w := newWorld(t)
	other := w.user()
	for _, u := range []string{w.owner, other} {
		for n := range 4 {
			w.commit(u, put(fmt.Sprintf("note-%d", n), []byte("text")))
		}
	}
	worker, out := w.copyOf(), logs(t)
	w.days(worker, 8)
	id := w.id(w.owner)
	require.Len(t, w.mem.under(id.Key("snap/")), 1)
	commit := id.Key(space.LogName(2))
	whole := string(w.mem.objects[commit])
	w.mem.objects[commit] = append([]byte(nil), whole...)
	w.mem.objects[commit][20] ^= 1
	before := w.mem.under(id.Key(""))

	w.days(worker, 10)
	require.Equal(t, before, w.mem.under(id.Key("")))
	require.Len(t, w.mem.under(w.id(other).Key("log/")), 1, "the other has its removal")
	require.Zero(t, worker.Counts()["failed"], "it is no work that failed")
	require.Equal(t, 1, strings.Count(out.String(), "muninn.index.space_damaged"))
	alerts := w.queue.Sent(alertRaised)
	require.Len(t, alerts, 1)
	require.JSONEq(t, `{"key":"muninn.space.damaged.`+w.owner+`","severity":"critical","data":{"space":"`+w.owner+`"}}`, string(alerts[0].Data))
	asked := 0
	w.mem.hooks(func(_, key string) error {
		if strings.HasPrefix(key, id.Key("log/")) {
			asked++
		}
		return nil
	}, nil)
	for range 20 {
		w.clock.Add(time.Hour)
		require.NoError(t, worker.Walk(t.Context()))
	}
	require.LessOrEqual(t, asked, 10, "once a day")
	w.mem.hooks(nil, nil)

	// It was given back: the work goes on, and that is told too.
	w.mem.objects[commit] = []byte(whole)
	w.days(worker, 2)
	require.Len(t, w.mem.under(id.Key("log/")), 1)
	require.Len(t, w.queue.Sent(alertCleared), 1)
	w.whole(w.owner, true)
}

// The log says how much of a deleted space went, all of it, however often the removal was begun.
func TestDeletedSpace_TheWholeCountIsTold(t *testing.T) {
	const more = 500
	prepare := func(t *testing.T, objects int) (*world, *syncBuffer) {
		w := newWorld(t)
		for n := range objects {
			w.mem.objects[w.id(w.owner).Key(fmt.Sprintf("v/x/%06d", n))] = nil
		}
		remove(w, w.owner)
		require.NoError(t, w.copyOf().Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
		return w, logs(t)
	}
	told := func(t *testing.T, w *world, out *syncBuffer, count int) {
		t.Helper()
		require.Empty(t, w.mem.under(w.id(w.owner).Key("")))
		require.Equal(t, 1, strings.Count(out.String(), "muninn.index.space_removed"))
		require.Contains(t, out.String(), fmt.Sprintf(`"count":%d}`, count))
		// The same message once more, and again after a day: nothing is left, and nothing is told.
		for range 2 {
			require.NoError(t, w.copyOf().Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
			require.NoError(t, w.copyOf().Look(t.Context()))
			w.clock.Add(day)
		}
		require.Equal(t, 1, strings.Count(out.String(), "muninn.index.space_removed"))
	}
	t.Run("in several units", func(t *testing.T) {
		w, out := prepare(t, mostRemoved+more)
		for range 3 {
			require.NoError(t, w.copyOf().Look(t.Context()))
		}
		told(t, w, out, mostRemoved+more)
	})
	t.Run("stopped after the last one", func(t *testing.T) {
		w, out := prepare(t, more)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		n := 0
		w.mem.hooks(nil, func(op, _ string) {
			if op == "delete" {
				if n++; n == more {
					stop()
				}
			}
		})
		_ = w.copyOf().Look(ctx)
		w.mem.hooks(nil, nil)
		require.Equal(t, more, n)
		require.NotContains(t, out.String(), "muninn.index.space_removed")
		require.NoError(t, w.copyOf().Look(t.Context()))
		told(t, w, out, more)
	})
}
