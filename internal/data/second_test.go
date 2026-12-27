package data

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/stretchr/testify/require"
)

// bytesRead builds a collection of n items anew and gives how many bytes of files were read from the store for it.
func bytesRead(t *testing.T, n int) (read int) {
	t.Helper()
	w := newWorld(t)
	h := w.huginn()
	w.many(n, n/100)
	h.Set(func(h *embedtest.Huginn) { h.Name = "other" })
	w.reindexMeaning()
	worker := w.indexer()
	w.mem.meets(func(op, key string) error {
		if op == "get" {
			w.mem.mu.Lock()
			defer w.mem.mu.Unlock()
			read += len(w.mem.objects[key])
		}
		return nil
	})
	w.run(worker)
	w.mem.meets(nil)
	return read
}

// What is read for a collection grows with its size, not with the square of it.
func TestRebuild_ReadsGrowWithTheSize(t *testing.T) {
	small, large := bytesRead(t, 300), bytesRead(t, 1200)
	t.Logf("%d bytes for 300 items, %d for 1200", small, large)
	require.Positive(t, small)
	require.Less(t, large, 6*small)
}

// A part that was paid for waits for the space when another works on it just then, and is not paid again.
func TestRebuild_ALeaseTakenWhileAPartComesBack(t *testing.T) {
	w, h, id := renamed(t)
	worker := w.indexer()
	var taken atomic.Bool
	released := make(chan struct{})
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func(inputs []string) {
			if !strings.HasPrefix(inputs[0], "item ") || !taken.CompareAndSwap(false, true) {
				return
			}
			lease, ok, err := w.indexer().Spaces.Lease(t.Context(), "index", w.user, time.Minute)
			require.NoError(t, err)
			require.True(t, ok)
			go func() {
				defer close(released)
				time.Sleep(1500 * time.Millisecond)
				lease.Release(context.Background())
			}()
		}
	})
	w.run(worker)
	<-released
	once(t, paidFor(h.Calls()), 200)
	require.Equal(t, 200, w.holds(id))
}

// stateBytes is what the user's space counts toward its limit.
func (w *world) stateBytes() int64 { return w.spaceNow().Bytes }

// Longer vectors that do not fit the space are refused before the first paid call, with how much room is missing.
func TestRebuild_NoRoomForLongerVectorsCostsNothing(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	w.many(200, 1)
	w.bytes = w.stateBytes() + 10<<10
	h.Set(func(h *embedtest.Huginn) { h.Dimension = 128 })
	w.reindexMeaning()
	h.Calls()
	w.run(w.indexer())
	require.Empty(t, sentItems(h.Calls()))
	all, err := w.h.Gate.Reindexing(t.Context())
	require.NoError(t, err)
	require.Len(t, all[0].Failed, 1)
	require.Equal(t, "space_full", all[0].Failed[0].Reason)
	require.Positive(t, all[0].Failed[0].MissingBytes)
}

// A collection with more segments than one commit removes is switched in a space near its limit.
func TestRebuild_SwitchNearTheLimit(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	got := w.do(w.token, "POST", collections, `{"path":"many","embed":true}`)
	require.Equal(t, 201, got.status, "%s", got.body)
	id := got.json(t)["id"].(string)
	long := strings.Repeat("word ", 1500)
	for u := range 240 {
		var list []string
		for i := range 4 {
			list = append(list, fmt.Sprintf(`{"id":"i%d","text":"item %d %s"}`, u*4+i, u*4+i, long))
		}
		w.items(id, strings.Join(list, ","))
	}
	w.bytes = w.stateBytes() + 64<<10
	h.Set(func(h *embedtest.Huginn) { h.Name = "other" })
	w.reindexMeaning()
	w.run(w.indexer())
	_, failed := w.order()
	require.Empty(t, failed)
	require.Equal(t, 960, w.holds(id))
}

// A space that filled up while its collection was built keeps the parts, and the same order goes on when there is room.
func TestRebuild_WaitsForRoomAndPaysOnce(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	id := w.many(200, 1)
	h.Set(func(h *embedtest.Huginn) { h.Dimension = 128 })
	w.reindexMeaning()
	h.Calls()
	limit := w.bytes
	var seen atomic.Bool
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func(inputs []string) {
			if strings.HasPrefix(inputs[0], "item ") && seen.CompareAndSwap(false, true) {
				w.bytes = w.stateBytes()
			}
		}
	})
	worker := w.indexer()
	require.NoError(t, worker.Reindex(t.Context()))
	require.False(t, w.orderDone())
	waiting, failed := w.order()
	require.Equal(t, "space_full", waiting)
	require.Equal(t, []string{"space_full"}, failed)
	require.NotEmpty(t, w.generation())
	paid := h.Calls()
	w.bytes = limit
	w.later()
	w.run(worker)
	once(t, sentItems(append(paid, h.Calls()...)), 200)
	require.Equal(t, 200, w.holds(id))
}

// sentItems is how often the text of each item was given to Huginn, under whatever name.
func sentItems(calls []embedtest.Call) map[string]int {
	out := map[string]int{}
	for _, c := range calls {
		for _, s := range c.Texts {
			if strings.HasPrefix(s, "item ") {
				out[s]++
			}
		}
	}
	return out
}

// Another copy gives the order a new number while this one works: this one stops, and builds nothing more under the old.
func TestRebuild_AnotherCopyChangedTheOrder(t *testing.T) {
	w, h, _ := renamed(t)
	table := w.h.Gate.Orders.(*whotest.Orders)
	var changed atomic.Bool
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func(inputs []string) {
			if !strings.HasPrefix(inputs[0], "item ") || !changed.CompareAndSwap(false, true) {
				return
			}
			all, err := table.Orders(context.Background())
			require.NoError(t, err)
			o := all[0]
			was := o.Number
			o.Number, o.Dimension = was+1, 128
			met, err := table.Change(context.Background(), was, o, time.Time{})
			require.NoError(t, err)
			require.True(t, met)
			// What it has on its way still comes.
		}
	})
	require.NoError(t, w.indexer().Reindex(t.Context()))
	require.Len(t, sentItems(h.Calls()), 64, "one part, which was asked for before the change")
}

// An order of the other kind while one runs does not throw away what was built.
func TestRebuild_AnOrderOfTheOtherKindPaysNothingAgain(t *testing.T) {
	w, h, id := renamed(t)
	var calls atomic.Int32
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func(inputs []string) {
			if strings.HasPrefix(inputs[0], "item ") && calls.Add(1) == 3 {
				h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
			}
		}
	})
	worker := w.indexer()
	require.NoError(t, worker.Reindex(t.Context()))
	paid := h.Calls()
	paid = paid[:len(paid)-1] // the last was not answered
	for len(paid) > 0 && len(sentItems(paid)) > 128 {
		paid = paid[:len(paid)-1]
	}
	h.Set(func(h *embedtest.Huginn) { h.Status, h.Meet = 0, nil })
	w.later()
	require.NoError(t, w.h.Gate.Reindex(t.Context(), credential.Caller{Kind: credential.User, User: w.user}, search.ReindexAll, "other"))
	for range 5 {
		require.NoError(t, worker.Reindex(t.Context()))
		w.later()
	}
	all, err := w.h.Gate.Orders.(*whotest.Orders).Orders(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 2)
	require.True(t, all[0].Done && all[1].Done)
	once(t, sentItems(append(paid, h.Calls()...)), 200)
	require.Equal(t, 200, w.holds(id))
}

// When a call fails in the middle of asking each text alone, what was answered is kept.
func TestRebuild_AnswersBeforeAFailedCallAreKept(t *testing.T) {
	w, h, id := renamed(t)
	h.Set(func(h *embedtest.Huginn) { h.Refuse, h.Limit = "item 10", "item 40" })
	worker := w.indexer()
	require.NoError(t, worker.Reindex(t.Context()))
	h.Set(func(h *embedtest.Huginn) { h.Limit = "" })
	w.later()
	w.run(worker)
	alone := 0
	for _, c := range h.Calls() {
		if len(c.Texts) == 1 && c.Texts[0] == "item 5" {
			alone++
		}
	}
	require.Equal(t, 1, alone)
	require.Equal(t, 200, w.holds(id))
}

// odd is the tables of a worker whose work on a space fails for a reason that is not known.
type odd struct{ tables }

func (odd) Collections(context.Context, int64, string) (map[string]domain.Rebuilt, error) {
	return nil, errors.New("something of this test")
}

// What fails again and again without a known reason is given up and named, and the order ends.
func TestRebuild_AnUnknownErrorDoesNotHoldTheOrder(t *testing.T) {
	w, _, _ := renamed(t)
	worker := w.indexer()
	worker.Orders = odd{w.h.Gate.Orders.(*whotest.Orders)}
	w.run(worker)
	_, failed := w.order()
	require.Equal(t, []string{"other"}, failed)
}

// The count before the first paid call holds the pieces of the notes too.
func TestRebuild_TheCountHoldsTheNotes(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	w.many(200, 1)
	w.remember(map[string]any{"text": "a heron stands in the water"})
	w.catchUp()
	h.Set(func(h *embedtest.Huginn) { h.Name = "other" })
	w.reindexMeaning()
	w.run(w.indexer())
	all, err := w.h.Gate.Reindexing(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 201, all[0].Items)
}

// A note that is written while the pieces of others are with Huginn is followed without waiting for them, and nothing
// is paid twice.
func TestLook_HuginnIsAskedWithoutTheSpace(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	w.remember(map[string]any{"text": "a heron stands in the water"})
	var asked atomic.Bool
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func([]string) {
			if !asked.CompareAndSwap(false, true) {
				return
			}
			lease, ok, err := w.indexer().Spaces.Lease(context.Background(), "index", w.user, time.Minute)
			require.NoError(t, err)
			require.True(t, ok, "the space is held while Huginn is asked")
			lease.Release(context.Background())
		}
	})
	w.catchUp()
	require.True(t, asked.Load())
}

// A collection that is deleted while an order is held leaves the parts at once.
func TestRebuild_ADeletedCollectionLeavesTheParts(t *testing.T) {
	w, h, id := renamed(t)
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func(inputs []string) {
			if strings.HasPrefix(inputs[0], "item 64 ") || strings.HasPrefix(inputs[0], "item 6") && len(inputs) > 1 {
				h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
			}
		}
	})
	require.NoError(t, w.indexer().Reindex(t.Context()))
	require.NotEmpty(t, w.generation())
	got := w.do(w.token, "DELETE", collections+"/"+id, "")
	require.Equal(t, 200, got.status, "%s", got.body)
	w.catchUp()
	require.Empty(t, w.generation())
}

// No order is taken while a copy of the release before may run: it knows nothing of the order.
func TestReindex_NotDuringAnUpgrade(t *testing.T) {
	w := newWorld(t)
	w.h.Gate.WriteOld = func(context.Context) bool { return true }
	err := w.h.Gate.Reindex(t.Context(), credential.Caller{Kind: credential.User, User: w.user}, search.ReindexAll, "other")
	require.ErrorContains(t, err, "upgrade_running")
}
