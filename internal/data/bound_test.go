package data

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// What needs more than the container can give to one request is refused at once, in every place that takes memory, and
// with a reason that does not ask to try again. A setting below that bound lets a larger request run alone.
func TestMemory_AboveTheBound_Refused(t *testing.T) {
	w := newWorld(t)
	table := w.create("t.db", "CREATE TABLE t (a)")
	collection := w.collection("a", 1, "l2")
	w.added(collection, items(0, 2)...)
	w.write(w.user, "me", "a.md", "apple")
	w.catchUp()

	calls := map[string]func() answer{
		"sql query":  func() answer { return w.query(table, "SELECT a FROM t") },
		"sql schema": func() answer { return w.do(w.token, "GET", "me/sql/schema?file="+table, "") },
		"sql exec":   func() answer { return w.exec(table, 1, "INSERT INTO t VALUES (1)") },
		"sql create": func() answer {
			return w.post("me/sql/create", map[string]any{"path": "u.db", "statements": list("CREATE TABLE u (a)")})
		},
		"collection": func() answer { return w.do(w.token, "GET", collections+"/"+collection, "") },
		"collection query": func() answer {
			return w.post(collections+"/"+collection+"/query", map[string]any{"vector": []float32{0}, "k": 1})
		},
		"loading of ids, upload": func() answer { return w.add(collection, items(5, 1)...) },
		"deletion by ids":        func() answer { return w.remove(collection, map[string]any{"ids": []string{"0"}}) },
		"deletion by filter":     func() answer { return w.remove(collection, map[string]any{"filter": map[string]any{"n": 1}}) },
		"search of a space":      func() answer { return w.post("me/search", map[string]any{"q": "apple"}) },
		"recall":                 func() answer { return w.post("me/memory/recall", map[string]any{"q": "apple"}) },
	}
	refused := func(name string, got answer) {
		t.Helper()
		require.Equal(t, 503, got.status, "%s: %s", name, got.body)
		require.Equal(t, "store_unavailable never_fits", got.said(t), name)
		require.Zero(t, w.h.room.used(), name)
		require.Zero(t, w.h.bodies.used(), name)
	}
	// The ids of the collection are kept after the first reading: with and without them another taking comes first.
	for _, forget := range []bool{true, false} {
		for name, call := range calls {
			if forget {
				w.h.known.Forget()
			}
			w.h.MemoryBound = func() int64 { return 8 << 20 }
			refused(name, call())
		}
		w.h.MemoryBound = nil
		require.Equal(t, 200, calls["collection query"]().status)
	}
	w.h.MemoryBound = func() int64 { return 1 << 10 }
	refused("a body", w.add(collection, items(7, 100)...))
	// In production the setting is never above the bound: a body that the route takes is still refused as never fitting.
	w.h.MemoryBytes = func() int64 { return 1 << 10 }
	refused("a body, the setting as low as the bound", w.add(collection, items(7, 100)...))

	// The setting is small and the container has room: it runs alone, as without a limit.
	w.h.MemoryBytes = func() int64 { return 8 << 20 }
	w.h.MemoryBound = func() int64 { return 1 << 30 }
	for _, name := range []string{"sql query", "collection query", "search of a space", "recall"} {
		got := calls[name]()
		require.Equal(t, 200, got.status, "%s: %s", name, got.body)
	}
}

// A table of a template takes its memory in the room of the statements: it waits while that is full, is refused when
// it never fits, and gives all back.
func TestReserve_IsARoomOfTheStatements(t *testing.T) {
	h := &Handlers{MemoryBytes: func() int64 { return 100 }, MemoryBound: func() int64 { return 100 }}
	h.room.patience = 50 * time.Millisecond

	v := h.Tables()
	require.NoError(t, v.Take(t.Context(), 80, 0))
	require.EqualValues(t, 80, h.room.used())
	require.ErrorContains(t, h.Tables().Take(t.Context(), 30, 0), "store_unavailable", "busy: it does not run beside a full room")
	require.EqualValues(t, 80, h.room.used())
	require.ErrorContains(t, h.Tables().Take(t.Context(), 101, 0), "store_unavailable", "never fits")
	v.Keep(10)
	require.EqualValues(t, 10, h.room.used())
	// The next step takes its files anew with it, and does not wait for itself.
	require.NoError(t, v.Take(t.Context(), 70, 10))
	require.EqualValues(t, 80, h.room.used())
	require.ErrorContains(t, v.Take(t.Context(), 90, 11), "store_unavailable", "never fits beside its files")
	v.Keep(0)
	v.Keep(0) // twice does nothing more
	require.Zero(t, h.room.used())
}

// The files of a version stay counted while it waits for its next step. It stands first then, so that later statements
// do not starve it, and a second version with files does not wait beside it.
func TestReserve_AVersionThatHoldsFiles(t *testing.T) {
	h := &Handlers{MemoryBytes: func() int64 { return 100 }, MemoryBound: func() int64 { return 100 }}
	h.room.patience = time.Minute
	a, b, statement := h.Tables(), h.Tables(), h.Tables()
	require.NoError(t, a.Take(t.Context(), 4, 0))
	require.NoError(t, b.Take(t.Context(), 4, 0))
	require.NoError(t, statement.Take(t.Context(), 40, 0))
	got := make(chan error, 1)
	go func() { got <- a.Take(t.Context(), 70, 4) }()
	require.Eventually(t, func() bool { return h.room.waits() == 1 }, 10*time.Second, time.Millisecond)
	require.EqualValues(t, 48, h.room.used(), "the files of both are counted while one waits")

	require.ErrorContains(t, b.Take(t.Context(), 4, 4), "store_unavailable", "at once: each would wait for the other")
	later := make(chan error, 1)
	go func() { later <- h.Tables().Take(t.Context(), 10, 0) }()
	require.Eventually(t, func() bool { return h.room.waits() == 2 }, 10*time.Second, time.Millisecond)

	b.Keep(0) // its files are closed
	statement.Keep(0)
	require.NoError(t, <-got, "up to the total, although it holds some")
	require.NoError(t, <-later)
	require.EqualValues(t, 84, h.room.used())
}

// A step that is given its room in the very moment in which its request ends takes nothing with it.
func TestReserve_GivenAndEndedAtOnce(t *testing.T) {
	h := &Handlers{MemoryBytes: func() int64 { return 100 }, MemoryBound: func() int64 { return 100 }}
	v := h.Tables()
	require.NoError(t, v.Take(t.Context(), 30, 0))
	ended, end := context.WithCancel(t.Context())
	end()
	for range 100 { // either may be seen first
		if v.Take(ended, 10, 30) == nil {
			v.Keep(30)
		}
		require.EqualValues(t, 30, h.room.used())
	}
	v.Keep(0)
	require.Zero(t, h.room.used())
}
