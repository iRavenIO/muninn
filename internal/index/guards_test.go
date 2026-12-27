package index

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

type clockOf = func(context.Context) (time.Time, error)

func at(when time.Time) clockOf {
	return func(context.Context) (time.Time, error) { return when, nil }
}

// Every removal by age asks for the earliest of the clocks: with this copy's own a year ahead, or with the store's
// behind, what is left of a collection, the log, the snapshots and the bytes that nothing names all stay.
func TestWalk_EveryRemovalAsksTheEarliestClock(t *testing.T) {
	for name, set := range map[string]func(w *world, right time.Time){
		"this one is a year ahead": func(w *world, right time.Time) {
			w.other, w.store = at(right), at(right)
			w.clock.Add(365 * day)
		},
		"the store is behind": func(w *world, right time.Time) {
			// It gave the objects times that are as far behind.
			w.store = at(right)
			w.clock.Add(365 * day)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.collection(w.owner, "a")
			w.add(w.owner, "a", map[string]float32{"1": 1})
			f := vec.FolderAt(w.state(w.owner), "a").File
			w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: f.ID, Base: 1})
			w.mem.objects[w.id(w.owner).Key("v/nobody/1-x")] = []byte("x")
			w.mem.made[w.id(w.owner).Key("v/nobody/1-x")] = w.clock.Now()
			_, err := w.open(w.spaces(), w.owner).WriteSnapshot(t.Context())
			require.NoError(t, err)
			before := w.mem.under("")
			set(w, w.clock.Now().Add(30*time.Minute))
			require.NoError(t, w.copyOf().Walk(t.Context()))
			require.Equal(t, before, w.mem.under(""))

			// The clocks are right again, a year later: all of it goes.
			w.other, w.store = nil, nil
			w.days(w.copyOf(), 20)
			for dir, left := range map[string]int{"v/": 0, "snap/": 1, "log/": 1} {
				require.Len(t, w.mem.under(w.id(w.owner).Key(dir)), left, dir)
			}
		})
	}
}

// A clock of a store that cannot be read removes nothing.
func TestWalk_TheStoresClockIsNotKnown(t *testing.T) {
	w := newWorld(t)
	f := w.commit(w.owner, put("a", []byte("1")))[0].File
	w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: f, Base: 1})
	w.clock.Add(365 * day)
	before := w.mem.under("")
	w.store = func(context.Context) (time.Time, error) { return time.Time{}, errAway }
	require.Error(t, w.copyOf().Walk(t.Context()))
	require.Equal(t, before, w.mem.under(""))
}

func TestStoreTime(t *testing.T) {
	w := newWorld(t)
	ask := StoreTime(w.mem)
	for range 3 {
		w.clock.Add(time.Hour)
		got, err := ask(t.Context())
		require.NoError(t, err)
		require.Equal(t, w.clock.Now(), got)
	}
	require.Contains(t, w.mem.under(""), ClockObject)
	for _, op := range []string{"put", "list"} {
		w.mem.hooks(func(o, _ string) error {
			if o == op {
				return errAway
			}
			return nil
		}, nil)
		_, err := ask(t.Context())
		require.True(t, errs.Is(err, "store_unavailable"), op)
	}
	w.mem.hooks(nil, nil)
	w.clock.Add(-w.clock.Now().Sub(time.Unix(0, 0)))
	_, err := ask(t.Context())
	require.Error(t, err, "a store that gives no time")
	// It is no space: the walk does not find it.
	id, _, found, err := w.spaces().Next(t.Context(), w.tenant, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, w.owner, id.Owner())
}

// A clock that is far behind holds back every removal by age. The figures say how far, and the admin is told, once an
// hour at most however many copies find it, and of its end.
func TestClocks_ThatAreApartAreTold(t *testing.T) {
	w := newWorld(t)
	out := logs(t)
	behind := time.Duration(0)
	w.store = func(context.Context) (time.Time, error) { return w.clock.Now().Add(-behind), nil }
	one, two := w.copyOf(), w.copyOf()
	walk := func(hours int) {
		for range hours * 12 {
			w.clock.Add(5 * time.Minute)
			require.NoError(t, one.Walk(t.Context()))
			require.NoError(t, two.Walk(t.Context()))
		}
	}
	walk(2)
	require.Equal(t, map[string]float64{"cache": 0, "store": 0}, one.Clocks())
	behind = 9 * time.Minute
	walk(2)
	require.Empty(t, w.queue.Sent(alertRaised))
	behind = 3 * day
	walk(6)
	for _, worker := range []*Worker{one, two} {
		require.Equal(t, map[string]float64{"cache": 0, "store": -3 * 86400}, worker.Clocks())
	}
	alerts := w.queue.Sent(alertRaised)
	require.LessOrEqual(t, len(alerts), 6)
	require.GreaterOrEqual(t, len(alerts), 5)
	require.JSONEq(t, `{"key":"muninn.index.clocks","severity":"warning","data":{"cache_seconds":0,"store_seconds":-259200}}`, string(alerts[0].Data))
	require.Equal(t, len(alerts), strings.Count(out.String(), "muninn.index.clocks_apart"))
	require.Empty(t, w.queue.Sent(alertCleared))
	behind = 0
	walk(3)
	require.Len(t, w.queue.Sent(alertCleared), 1)
	require.Len(t, w.queue.Sent(alertRaised), len(alerts))
}

// The work on one space has its time, well inside the lease: after that another copy may have it.
func TestUnit_HasItsTime(t *testing.T) {
	w := newWorld(t)
	worker, ran := w.copyOf(), false
	began := time.Now()
	require.NoError(t, worker.unit(t.Context(), w.owner, func(ctx context.Context, _ space.ID, _ *space.Lease) error {
		ran = true
		end, ok := ctx.Deadline()
		require.True(t, ok)
		require.WithinDuration(t, began.Add(unitFor), end, time.Minute)
		return nil
	}))
	require.True(t, ran)
	require.LessOrEqual(t, unitFor+2*time.Minute, leaseLife)
}

// A space that is full is merged all the same, also when the new segment is a little larger than those it stands for.
func TestMerge_InAFullSpace(t *testing.T) {
	w := newWorld(t)
	const rows = 100
	w.bounds = vec.Bounds{Rows: 3 * rows, Bytes: 8 << 20} // so that few are merged at once
	w.dense = true
	w.collection(w.owner, "a")
	for n := range 9 {
		items := map[string]float32{}
		for i := range rows {
			items[fmt.Sprintf("%0*d", vec.MaxID, n*rows+i)] = 1
		}
		w.add(w.owner, "a", items)
	}
	was := w.state(w.owner).Bytes
	w.limit = 1
	worker := w.copyOf()
	w.follow(worker)
	require.EqualValues(t, 1, worker.Counts()["merged"])
	require.Less(t, w.segments(w.owner, "a"), 9)
	require.Greater(t, w.state(w.owner).Bytes, was, "else the test shows nothing")
	w.limit = 1 << 30
	require.Len(t, w.holds(w.owner, "a"), 9*rows)
}

// A space without a header whose owner is not known to be deleted has lost its key. Nothing of it goes, however long
// and whatever a message says, and the admin is told until it is there again.
func TestHeadless_OfSomebodyWhoIsThere(t *testing.T) {
	w := newWorld(t)
	w.commit(w.owner, put("note.md", []byte("text")))
	name := w.id(w.owner).Key(space.HeaderName)
	header := w.mem.objects[name]
	remove(w, w.owner)
	w.gone[w.owner] = false
	before := w.mem.under("")
	worker, out := w.copyOf(), logs(t)
	for range 5 {
		w.days(worker, 1)
		require.NoError(t, worker.Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
		require.NoError(t, worker.Look(t.Context()))
		require.Equal(t, before, w.mem.under(""))
	}
	require.Zero(t, worker.Counts()["failed"])
	require.Contains(t, out.String(), "muninn.space.not_opened")
	alerts := w.queue.Sent(alertRaised)
	require.Len(t, alerts, 5)
	require.JSONEq(t, `{"key":"muninn.space.not_opened.`+w.owner+`","severity":"critical","data":{"space":"`+w.owner+`"}}`, string(alerts[0].Data))
	w.mem.objects[name] = header
	w.days(worker, 1)
	require.Len(t, w.queue.Sent(alertCleared), 1)
	require.NotNil(t, w.state(w.owner).At("note.md"))
}

// Whether the owner was deleted cannot be known now: nothing goes, and the message is not forgotten.
func TestDeletedSpace_TheTableIsAway(t *testing.T) {
	w := newWorld(t)
	remove(w, w.owner)
	w.mem.objects[w.id(w.owner).Key("v/x/1")] = nil
	worker := w.copyOf()
	dead := worker.Dead
	worker.Dead = func(context.Context, string) (bool, error) {
		return false, errs.New("store_unavailable", map[string]any{"store": "database"})
	}
	require.NoError(t, worker.Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
	require.NoError(t, worker.Look(t.Context()))
	require.Len(t, w.mem.under(w.id(w.owner).Key("")), 1)
	worker.Dead = dead
	w.clock.Add(time.Minute)
	require.NoError(t, worker.Look(t.Context()))
	require.Empty(t, w.mem.under(w.id(w.owner).Key("")))
}
