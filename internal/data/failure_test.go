package data

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The rows of the failure table that a fake can show.

// The object store is down: 503 store_unavailable on everything.
func TestFailure_ObjectStoreDown(t *testing.T) {
	w := newWorld(t)
	w.write(w.user, "me", "a.md", "apple")
	w.catchUp()
	w.mem.meets(func(string, string) error { return errAway })
	for _, c := range [][3]string{
		{"POST", "me/search", `{"q":"apple"}`},
		{"GET", "me/memory", ""},
		{"POST", "me/memory", `{"text":"pear"}`},
		{"GET", "me/collections", ""},
		{"POST", "me/collections", `{"path":"x","dimension":2}`},
	} {
		got := w.do(w.token, c[0], c[1], c[2])
		require.Equal(t, 503, got.status, "%s %s %s", c[0], c[1], got.body)
		require.Contains(t, got.said(t), "store_unavailable", "%s %s", c[0], c[1])
	}
}

// The queue is down: writes are accepted, and the index follows by listing.
func TestFailure_QueueDown(t *testing.T) {
	w := newWorld(t)
	w.queue.SetDown(true)
	id := w.remember(map[string]any{"text": "apple"})["id"]
	require.NoError(t, w.indexer().Walk(t.Context()))
	got := w.post("me/memory/recall", map[string]any{"q": "apple"})
	require.Equal(t, []string{"apple"}, recalled(t, got), "%v", id)
}
