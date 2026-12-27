package data

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/stretchr/testify/require"
)

// embedded makes a collection with two items whose vectors Muninn makes.
func (w *world) embedded() string {
	w.t.Helper()
	got := w.do(w.token, "POST", collections, `{"path":"things","embed":true}`)
	require.Equal(w.t, 201, got.status, "%s", got.body)
	id := got.json(w.t)["id"].(string)
	w.items(id, `{"id":"car","text":"the automobile is red","tags":{"n":1}},{"id":"cat","text":"a feline sleeps"}`)
	return id
}

func (w *world) items(id, items string) {
	w.t.Helper()
	got := w.do(w.token, "POST", collections+"/"+id+"/items", `{"items":[`+items+`]}`)
	require.Equal(w.t, 200, got.status, "%s", got.body)
}

func (w *world) reindexMeaning() {
	w.t.Helper()
	require.NoError(w.t, w.h.Gate.Reindex(w.t.Context(), credential.Caller{Kind: credential.User, User: w.user}, search.ReindexMeaning, w.h.Embed.Set()))
}

func (w *world) orderDone() bool {
	w.t.Helper()
	all, err := w.h.Gate.Orders.(*whotest.Orders).Orders(w.t.Context())
	require.NoError(w.t, err)
	require.Len(w.t, all, 1)
	return all[0].Done
}

func (w *world) closest(id, text string) []found {
	w.t.Helper()
	return w.nearest(id, map[string]any{"text": text, "k": 10})
}

// After the embedding name changed a collection is searched with its own name until it is built anew, and then with the
// new one. What was built is not built again.
func TestReindex_CollectionsAreBuiltAnew(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	id := w.embedded()
	w.catchUp()

	h.Set(func(h *embedtest.Huginn) { h.Name = "other" })
	h.Calls()
	require.Equal(t, "car", w.closest(id, "vehicle")[0].ID)
	require.Equal(t, embedtest.Name, h.Calls()[0].Model, "the name it was made with")

	h.Set(func(h *embedtest.Huginn) { h.Dimension = 32 })
	got := w.do(w.token, "POST", collections+"/"+id+"/query", `{"text":"vehicle","k":1}`)
	require.Equal(t, "embed_unavailable not_ready", got.said(t), "the old name no longer answers as it did")

	w.reindexMeaning()
	worker := w.indexer()
	require.NoError(t, worker.Reindex(t.Context()))
	require.True(t, w.orderDone())
	h.Calls()
	list := w.closest(id, "vehicle")
	require.Equal(t, []string{"car", "cat"}, names(list))
	require.Equal(t, 2, w.holds(id))
	require.Equal(t, "other", h.Calls()[0].Model)

	w.items(id, `{"id":"dog","text":"a dog barks"}`)
	require.Equal(t, 3, w.holds(id))
	h.Calls()
	require.NoError(t, worker.Reindex(t.Context()))
	require.Empty(t, h.Calls())
}

// A write that comes while a collection is built anew is not lost.
func TestReindex_WriteInTheMiddleWins(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	id := w.embedded()
	w.catchUp()
	h.Set(func(h *embedtest.Huginn) { h.Name = "other" })
	w.reindexMeaning()

	var once atomic.Bool
	wrote := false
	w.mem.meets(func(op, key string) error {
		// The first thing that is written by the order: then a user writes too.
		if strings.HasPrefix(op, "put") || strings.HasPrefix(op, "Put") {
			if once.CompareAndSwap(false, true) {
				wrote = true
				w.items(id, `{"id":"dog","text":"a dog barks"}`)
			}
		}
		return nil
	})
	worker := w.indexer()
	require.NoError(t, worker.Reindex(t.Context()))
	w.mem.meets(nil)
	require.True(t, wrote)
	for range 3 {
		w.h.Gate.Clock.(interface{ Add(time.Duration) }).Add(time.Hour)
		require.NoError(t, worker.Reindex(t.Context()))
	}
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user})
	require.True(t, w.orderDone())
	require.Equal(t, 3, w.holds(id))
}

// A search of a space whose index has stopped at its largest size says so, and another says nothing of it.
func TestSearch_SaysThatTheIndexIsIncomplete(t *testing.T) {
	w := newWorld(t)
	w.write(w.user, "me", "a.md", "apple")
	w.remember(map[string]any{"text": "apple"})
	w.catchUp()
	ask := func(path string) map[string]any {
		got := w.post(path, map[string]any{"q": "apple"})
		require.Equal(t, 200, got.status, "%s", got.body)
		return got.json(t)
	}
	require.NotContains(t, ask("me/search"), "incomplete")
	require.NotContains(t, ask("me/memory/recall"), "incomplete")
	require.NoError(t, w.cache.Set(t.Context(), search.FullKey(w.user), "1", time.Hour))
	require.Equal(t, true, ask("me/search")["incomplete"])
	require.Equal(t, true, ask("me/memory/recall")["incomplete"])
}
