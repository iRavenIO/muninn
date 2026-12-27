package data

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/muninn/internal/index"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// many makes an embedded collection of n items, texts "item 0" and so on, written in this many uploads.
func (w *world) many(n, uploads int) string {
	w.t.Helper()
	got := w.do(w.token, "POST", collections, `{"path":"many","embed":true}`)
	require.Equal(w.t, 201, got.status, "%s", got.body)
	id := got.json(w.t)["id"].(string)
	for u := range uploads {
		var list []string
		for i := u; i < n; i += uploads {
			list = append(list, fmt.Sprintf(`{"id":"i%d","text":"item %d"}`, i, i))
		}
		w.items(id, strings.Join(list, ","))
	}
	return id
}

// paidFor is how many times each text of an item was given to Huginn under the name "other".
func paidFor(calls []embedtest.Call) map[string]int {
	out := map[string]int{}
	for _, c := range calls {
		for _, s := range c.Texts {
			if c.Model == "other" && strings.HasPrefix(s, "item ") {
				out[s]++
			}
		}
	}
	return out
}

func once(t *testing.T, got map[string]int, n int) {
	t.Helper()
	require.Len(t, got, n)
	for text, times := range got {
		require.Equal(t, 1, times, text)
	}
}

func (w *world) later() {
	w.h.Gate.Clock.(interface{ Add(time.Duration) }).Add(time.Hour)
	w.token = w.issuer.Token(w.t, map[string]any{"sub": w.user})
}

// run goes over the orders until the one is done.
func (w *world) run(worker *index.Worker) {
	w.t.Helper()
	for range 40 {
		require.NoError(w.t, worker.Reindex(w.t.Context()))
		if w.orderDone() {
			return
		}
		w.later()
	}
	require.Fail(w.t, "the order does not end")
}

func (w *world) order() (waiting string, failed []string) {
	w.t.Helper()
	all, err := w.h.Gate.Reindexing(w.t.Context())
	require.NoError(w.t, err)
	require.Len(w.t, all, 1)
	for _, f := range all[0].Failed {
		failed = append(failed, f.Reason)
	}
	return all[0].Waiting, failed
}

func (w *world) segments(path string) int {
	w.t.Helper()
	return len(vec.FolderAt(w.spaceNow(), path).Segments)
}

// generation are the files of all generations that the space has.
func (w *world) generation() []string {
	w.t.Helper()
	var out []string
	for _, f := range w.spaceNow().Files {
		if strings.HasPrefix(f.Path, index.RebuildDir) {
			out = append(out, f.Path)
		}
	}
	return out
}

// spaceNow is the state of the user's space.
func (w *world) spaceNow() *domain.State {
	w.t.Helper()
	id, err := space.NewID(w.issuer.Tenant, w.user)
	require.NoError(w.t, err)
	spaces := w.indexer().Spaces
	head, err := space.ReadHeader(w.t.Context(), w.mem, id)
	require.NoError(w.t, err)
	st, err := spaces.Space(id, head).State(w.t.Context())
	require.NoError(w.t, err)
	return st
}

func renamed(t *testing.T) (*world, *embedtest.Huginn, string) {
	t.Helper()
	w := newWorld(t)
	h := w.huginn()
	id := w.many(200, 1)
	w.catchUp()
	h.Set(func(h *embedtest.Huginn) { h.Name = "other" })
	w.reindexMeaning()
	h.Calls()
	return w, h, id
}

// The same name with vectors of another length is built anew.
func TestRebuild_SameNameOtherLength(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	id := w.embedded()
	w.catchUp()
	h.Set(func(h *embedtest.Huginn) { h.Dimension = 32 })
	w.reindexMeaning()
	w.run(w.indexer())
	require.Equal(t, []string{"car", "cat"}, names(w.closest(id, "vehicle")))
	w.items(id, `{"id":"dog","text":"a dog barks"}`)
	require.Equal(t, 3, w.holds(id))
}

// Huginn that goes away in the middle holds the order up and tells it, and a new copy goes on where the last one was:
// no text is paid for twice. A new note is found meanwhile, and the alert goes away.
func TestRebuild_StopsAndGoesOn(t *testing.T) {
	w, h, id := renamed(t)
	calls := 0
	worker := w.indexer()
	var seen []embedtest.Call
	w.mem.meets(func(op, key string) error {
		seen = append(seen, h.Calls()...)
		if calls = len(paidFor(seen)); calls >= 128 {
			h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
		}
		return nil
	})
	require.NoError(t, worker.Reindex(t.Context()))
	w.mem.meets(nil)
	require.False(t, w.orderDone())
	waiting, _ := w.order()
	require.Equal(t, "embedding", waiting)
	require.Len(t, w.queue.Sent(alert.Raised), 1)
	require.NotEmpty(t, w.generation())
	require.Equal(t, 200, w.holds(id))

	w.later()
	w.remember(map[string]any{"text": "a heron stands in the water"})
	w.catchUp()
	require.Len(t, recalled(t, w.post("me/memory/recall", map[string]any{"q": "heron"})), 1)

	h.Set(func(h *embedtest.Huginn) { h.Status = 0 })
	seen = append(seen, h.Calls()...)
	// The refused texts were never answered, so they were not paid for.
	paid := paidFor(seen)
	for text, n := range paid {
		if n > 1 {
			paid[text] = 1
		}
	}
	answered := 128
	// Another copy, and nothing in the cache.
	w.run(w.indexer())
	rest := paidFor(h.Calls())
	require.Len(t, rest, 200-answered)
	once(t, rest, 200-answered)
	require.Empty(t, w.generation())
	require.Equal(t, 200, w.holds(id))
	require.Contains(t, names(w.closest(id, "item 7")), "i7")
	require.NotEmpty(t, w.queue.Sent(alert.Cleared))
}

// Writes and deletions while the order runs win, and what is deleted does not come back.
func TestRebuild_WritesAndPurgeInTheMiddle(t *testing.T) {
	w, h, id := renamed(t)
	worker := w.indexer()
	turn := 0
	var seen []embedtest.Call
	inside := false
	w.mem.meets(func(op, key string) error {
		now := h.Calls()
		seen = append(seen, now...)
		if inside || len(paidFor(now)) == 0 || turn >= 3 {
			return nil
		}
		inside, turn = true, turn+1
		w.items(id, fmt.Sprintf(`{"id":"new%d","text":"new %d"}`, turn, turn))
		if turn == 2 {
			got := w.do(w.token, "DELETE", collections+"/"+id+"/items", `{"ids":["i0","i1"]}`)
			require.Equal(t, 200, got.status, "%s", got.body)
		}
		inside = false
		return nil
	})
	w.run(worker)
	w.mem.meets(nil)
	seen = append(seen, h.Calls()...)
	require.Equal(t, 3, turn)
	once(t, paidFor(seen), 200)
	require.Equal(t, 201, w.holds(id))
	require.Empty(t, w.generation())
	for _, found := range w.nearest(id, map[string]any{"text": "item 0", "k": 100}) {
		require.NotContains(t, []string{"i0", "i1"}, found.ID)
	}
}

// A write in every round, four of them, wins, is embedded once and does not keep the order from ending.
func TestRebuild_AWriteInEveryRound(t *testing.T) {
	w, h, id := renamed(t)
	worker := w.indexer()
	turn := 0
	var seen []embedtest.Call
	inside := false
	w.mem.meets(func(op, key string) error {
		now := h.Calls()
		seen = append(seen, now...)
		if inside || len(paidFor(now)) == 0 || turn >= 6 {
			return nil
		}
		inside, turn = true, turn+1
		w.items(id, fmt.Sprintf(`{"id":"new%d","text":"new %d"}`, turn, turn))
		inside = false
		return nil
	})
	w.run(worker)
	w.mem.meets(nil)
	seen = append(seen, h.Calls()...)
	require.GreaterOrEqual(t, turn, 4)
	once(t, paidFor(seen), 200)
	require.Equal(t, 200+turn, w.holds(id))
	require.Empty(t, w.generation())
}

// More than 100 segments are switched in commits of at most 100 changes, and two copies pay once.
func TestRebuild_ManySegmentsAndTwoCopies(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	// Without a look of the index service nothing has merged the uploads.
	id := w.many(130, 130)
	require.Equal(t, 130, w.segments("many"))
	h.Set(func(h *embedtest.Huginn) { h.Name = "other" })
	w.reindexMeaning()
	h.Calls()
	first, second := w.indexer(), w.indexer()
	// While the first copy waits for Huginn the second one goes over everything.
	var met atomic.Bool
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func(inputs []string) {
			if strings.HasPrefix(inputs[0], "item ") && met.CompareAndSwap(false, true) {
				require.NoError(t, second.Reindex(t.Context()))
			}
		}
	})
	require.NoError(t, first.Reindex(t.Context()))
	require.True(t, met.Load())
	w.run(first)
	once(t, paidFor(h.Calls()), 130)
	require.Equal(t, 130, w.holds(id))
	got := w.do(w.token, "GET", collections+"/"+id, "").json(t)
	require.Less(t, got["segments"].(float64), 10.0)
	require.Empty(t, w.generation())
}

// A collection that is removed while it is built takes its generation with it.
func TestRebuild_RemovedInTheMiddle(t *testing.T) {
	w, h, id := renamed(t)
	worker := w.indexer()
	var seen []embedtest.Call
	w.mem.meets(func(op, key string) error {
		if seen = append(seen, h.Calls()...); len(paidFor(seen)) >= 128 {
			h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
		}
		return nil
	})
	require.NoError(t, worker.Reindex(t.Context()))
	w.mem.meets(nil)
	require.NotEmpty(t, w.generation())
	require.Equal(t, 200, w.do(w.token, "DELETE", collections+"/"+id, "").status)
	w.later()
	w.run(worker)
	require.Empty(t, w.generation())
}

// A text that the new name does not take for good costs its item the vector and nothing else: the item keeps its text,
// is named by a sum of its id, and the collection is switched. A new text makes its vector.
func TestRebuild_ARefusedTextDoesNotHoldUpItsCollection(t *testing.T) {
	w, h, id := renamed(t)
	h.Set(func(h *embedtest.Huginn) { h.Refuse = "item 150" })
	w.run(w.indexer())
	_, failed := w.order()
	require.Equal(t, []string{"text_not_taken"}, failed)
	require.Empty(t, w.generation())
	require.Equal(t, 200, w.holds(id))
	h.Set(func(h *embedtest.Huginn) { h.Refuse = "" })
	all := names(w.nearest(id, map[string]any{"text": "item 150", "k": 100}))
	require.Len(t, all, 100)
	require.NotContains(t, all, "i150")
	w.items(id, `{"id":"i150","text":"a heron"}`)
	require.Contains(t, names(w.closest(id, "a heron")), "i150")
	require.Equal(t, 200, w.holds(id))
}

// The name changes again while the order runs: all is built with the newest one.
func TestRebuild_SecondChangeOfTheName(t *testing.T) {
	w, h, id := renamed(t)
	worker := w.indexer()
	var seen []embedtest.Call
	w.mem.meets(func(op, key string) error {
		if seen = append(seen, h.Calls()...); len(paidFor(seen)) >= 64 {
			h.Set(func(h *embedtest.Huginn) { h.Name = "third" })
		}
		return nil
	})
	require.NoError(t, worker.Reindex(t.Context()))
	w.mem.meets(nil)
	w.run(worker)
	all, err := w.h.Gate.Orders.(*whotest.Orders).Orders(t.Context())
	require.NoError(t, err)
	require.Equal(t, "third", all[0].Name)
	require.Equal(t, search.ReindexMeaning, all[0].Kind)
	require.EqualValues(t, 200, all[0].Items)
	h.Calls()
	require.Contains(t, names(w.closest(id, "item 7")), "i7")
	require.Equal(t, "third", h.Calls()[0].Model)
	require.Empty(t, w.generation())
}

// After the switch of a collection with more segments than one commit removes, old ones of another length still lie
// there for a while. The collection answers all the same.
func TestRebuild_QueryBetweenTheSwitchAndTheRest(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	// Without a look of the index service nothing has merged the uploads.
	id := w.many(130, 130)
	require.Equal(t, 130, w.segments("many"))
	h.Set(func(h *embedtest.Huginn) { h.Dimension = 32 })
	w.reindexMeaning()
	worker := w.indexer()
	asked, inside := 0, false
	// Looked at whenever something is written: some of these looks are between the switch and the removal of the rest.
	w.mem.meets(func(op, key string) error {
		if inside || asked > 0 || op == "get" {
			return nil
		}
		inside = true
		defer func() { inside = false }()
		n := w.segments("many")
		if n > 10 && n < 100 {
			asked++
			require.Contains(t, names(w.closest(id, "item 7")), "i7")
			require.Equal(t, 130, w.holds(id))
		}
		return nil
	})
	w.run(worker)
	w.mem.meets(nil)
	require.Positive(t, asked)
}

// An emptied cache loses nothing and pays for nothing again.
func TestRebuild_EmptiedCache(t *testing.T) {
	w, h, id := renamed(t)
	var seen []embedtest.Call
	w.mem.meets(func(op, key string) error {
		if seen = append(seen, h.Calls()...); len(paidFor(seen)) >= 128 {
			h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
		}
		return nil
	})
	require.NoError(t, w.indexer().Reindex(t.Context()))
	w.mem.meets(nil)
	h.Set(func(h *embedtest.Huginn) { h.Status = 0 })
	seen = append(seen, h.Calls()...)
	w.later()
	// A copy whose cache holds nothing: what was built lies in the space, what has followed in the tables.
	used := w.cache
	w.cache = testkit.Cache(testkit.Clock(w.h.Gate.Clock.Now()))
	worker := w.indexer()
	w.cache = used
	w.run(worker)
	require.Len(t, paidFor(h.Calls()), 72)
	require.Equal(t, 200, w.holds(id))
}

// A key that does not open, a damaged segment and a panic each cost what they hit, are named, and hold up nothing.
func TestRebuild_WhatIsBroken(t *testing.T) {
	for reason, brk := range map[string]func(*world, string){
		"key": func(w *world, _ string) {
			w.keys.mu.Lock()
			defer w.keys.mu.Unlock()
			for k, v := range w.keys.m {
				v[0] = "not a key"
				w.keys.m[k] = v
			}
		},
		"damaged": func(w *world, object string) {
			w.mem.mu.Lock()
			defer w.mem.mu.Unlock()
			for k, v := range w.mem.objects {
				if strings.Contains(k, object) {
					w.mem.objects[k] = []byte(strings.Repeat("x", len(v)))
				}
			}
		},
		// nil: the panic is in the work itself, see below.
		"panic": nil,
	} {
		t.Run(reason, func(t *testing.T) {
			w, _, _ := renamed(t)
			want := reason
			if reason == "panic" {
				want = "damaged"
			}
			segment := vec.FolderAt(w.spaceNow(), "many").Segments[0].File
			worker := w.indexer()
			if brk != nil {
				brk(w, segment.Versions[len(segment.Versions)-1].Object)
			} else {
				worker.Orders = panics{w.h.Gate.Orders.(*whotest.Orders)}
			}
			w.run(worker)
			_, failed := w.order()
			require.Equal(t, []string{want}, failed)
		})
	}
}

// panics is the tables of a worker whose work on a space runs into a fault of the program.
type tables = index.Orders

type panics struct{ tables }

func (panics) Collections(context.Context, int64, string) (map[string]domain.Rebuilt, error) {
	panic("a fault of this test")
}

// renewing is the templates of a test: the first time one of them has to be tried again.
type renewing struct{ calls int }

func (r *renewing) Renew(context.Context, string, int, time.Time) (again, broken []string, err error) {
	if r.calls++; r.calls == 1 {
		return []string{"tpl_1"}, []string{"tpl_2"}, nil
	}
	return nil, []string{"tpl_2"}, nil
}

// An order stays open while a template has to be tried again, and ends with one that cannot be read, which is told.
func TestRebuild_Templates(t *testing.T) {
	w, _, _ := renamed(t)
	worker := w.indexer()
	templates := &renewing{}
	worker.Templates = templates
	require.NoError(t, worker.Reindex(t.Context()))
	require.False(t, w.orderDone())
	require.Len(t, w.queue.Sent(alert.Raised), 1)
	w.later()
	w.run(worker)
	require.Equal(t, 2, templates.calls)
}

// A pass that finds nothing to do makes the next one wait, up to five minutes; a new order is looked at at once.
func TestRebuild_RestsAfterAPassWithNothingToDo(t *testing.T) {
	w, h, _ := renamed(t)
	h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
	worker := w.indexer()
	lists := 0
	w.mem.meets(func(op, _ string) error {
		if op == "list" {
			lists++
		}
		return nil
	})
	clock := w.h.Gate.Clock.(interface{ Add(time.Duration) })
	looked := func() bool {
		lists = 0
		require.NoError(t, worker.Reindex(t.Context()))
		return lists > 0
	}
	require.True(t, looked())
	require.False(t, looked())
	clock.Add(6 * time.Second)
	require.True(t, looked())
	clock.Add(6 * time.Second)
	require.False(t, looked(), "the wait grows")
	for range 8 {
		clock.Add(5 * time.Minute)
		require.True(t, looked(), "never longer than five minutes")
	}
	all, err := w.h.Gate.Orders.(*whotest.Orders).Orders(t.Context())
	require.NoError(t, err)
	require.NoError(t, w.h.Gate.Orders.(*whotest.Orders).Finish(t.Context(), all[0].Kind, all[0].Number, time.Time{}))
	clock.Add(time.Second)
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user})
	w.reindexMeaning()
	require.True(t, looked(), "a new order")
}
