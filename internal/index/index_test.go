package index

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/stretchr/testify/require"
)

// syncBuffer is what the log writes to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func logs(t *testing.T) *syncBuffer {
	t.Helper()
	out := &syncBuffer{}
	logx.Setup(out, "index", false)
	t.Cleanup(func() { logx.Setup(&syncBuffer{}, "", false) })
	return out
}

// remove is what the service `store` does of a deleted user's space: the proof stands in the table, and the header goes.
func remove(w *world, owner string) {
	w.t.Helper()
	w.gone[owner] = true
	require.NoError(w.t, w.mem.Delete(w.t.Context(), w.id(owner).Key(space.HeaderName)))
}

// The prefix of a deleted space is empty after the look, and every other space has all it had, also one whose id
// begins with the same letters. A message that comes twice, late, or about a space that is there removes nothing.
func TestDeletedSpace_PrefixEmpty(t *testing.T) {
	w := newWorld(t)
	worker := w.copyOf()
	other := w.user()
	for _, u := range []string{w.owner, other} {
		w.collection(u, "a")
		w.add(u, "a", map[string]float32{"1": 1})
		w.commit(u, put("note.md", []byte("text")))
	}
	near := strings.TrimSuffix(w.id(w.owner).Key(""), "/") + "x/v/1"
	w.mem.objects[near] = nil
	kept := w.mem.under(w.id(other).Key(""))
	gone := message(t, map[string]any{"space": w.owner})

	require.NoError(t, worker.Deleted(t.Context(), gone))
	require.NoError(t, worker.Look(t.Context()))
	require.Len(t, w.mem.under(w.id(w.owner).Key("")), 1+3+3, "its header is there, so it was not deleted")

	remove(w, w.owner)
	for range 2 {
		require.NoError(t, worker.Deleted(t.Context(), gone))
		require.NoError(t, worker.Look(t.Context()))
		require.Empty(t, w.mem.under(w.id(w.owner).Key("")))
		require.Equal(t, kept, w.mem.under(w.id(other).Key("")))
		require.Contains(t, w.mem.under(""), near)
	}
	require.EqualValues(t, 1, worker.Counts()["spaces_removed"])
	require.EqualValues(t, 6, worker.Counts()["objects_removed"])
	for _, k := range []string{"head", "size"} {
		_, ok, err := w.cache.Get(t.Context(), cache.Key("muninn", k, w.owner))
		require.NoError(t, err)
		require.False(t, ok, k)
	}
	// A commit that was told before the end and is heard after it.
	w.told(worker)
	require.NoError(t, worker.Look(t.Context()))
	require.Zero(t, worker.Counts()["failed"])
}

// A space whose message was lost is found by the walk; it goes only when its header was missing for a day.
func TestDeletedSpace_WithoutItsMessage(t *testing.T) {
	w := newWorld(t)
	worker := w.copyOf()
	w.commit(w.owner, put("note.md", []byte("text")))
	id := w.id(w.owner)
	header := w.mem.objects[id.Key(space.HeaderName)]
	remove(w, w.owner)
	walk := func() {
		t.Helper()
		require.NoError(t, worker.Walk(t.Context()))
		require.NoError(t, worker.Look(t.Context()))
	}
	walk()
	w.clock.Add(23 * time.Hour)
	walk()
	require.Len(t, w.mem.under(id.Key("")), 2)
	// It is there again: the time counts from the beginning when it goes once more.
	w.mem.objects[id.Key(space.HeaderName)] = header
	w.gone[w.owner] = false
	w.clock.Add(2 * time.Hour)
	walk()
	remove(w, w.owner)
	w.clock.Add(2 * time.Hour)
	walk()
	require.NotEmpty(t, w.mem.under(id.Key("")))
	w.clock.Add(25 * time.Hour)
	walk()
	require.Empty(t, w.mem.under(id.Key("")))
}

// A removal that is stopped anywhere goes on at the next look.
func TestDeletedSpace_StopsAnywhere(t *testing.T) {
	for step := 1; ; step++ {
		w := newWorld(t)
		w.commit(w.owner, put("a", []byte("1")), put("b", []byte("1")))
		remove(w, w.owner)
		require.NoError(t, w.copyOf().Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
		n := 0
		w.mem.hooks(func(string, string) error {
			if n++; n == step {
				return errAway
			}
			return nil
		}, nil)
		_ = w.copyOf().Look(t.Context())
		w.mem.hooks(nil, nil)
		require.NoError(t, w.copyOf().Look(t.Context()))
		require.Empty(t, w.mem.under(w.id(w.owner).Key("")), "%d", step)
		if n < step {
			require.Greater(t, step, 4)
			return
		}
	}
}

// Old versions, the trash, bytes that nothing names, snapshots and commits go once a day, by the installation's own
// numbers, and the size of the space is told.
func TestWalk_KeepsToThePolicy(t *testing.T) {
	w := newWorld(t)
	w.policy = space.Policy{KeepFor: 2 * day, KeepCount: 1, TrashFor: 3 * day}
	r := w.commit(w.owner, put("a", []byte("old")), put("gone-name", []byte("gone")))
	w.commit(w.owner, space.Change{Op: domain.OpPut, FileID: r[0].File, Base: 1, Body: strings.NewReader("newer"), Size: 5},
		space.Change{Op: domain.OpDelete, FileID: r[1].File, Base: 1})
	require.NoError(t, w.cache.Del(t.Context(), cache.Key("muninn", "size", w.owner)))
	worker := w.copyOf()
	require.NoError(t, worker.Walk(t.Context()))
	size, _, err := w.cache.Get(t.Context(), cache.Key("muninn", "size", w.owner))
	require.NoError(t, err)
	require.Contains(t, size, `"bytes":12,`)
	require.Len(t, w.mem.under(w.id(w.owner).Key("v/")), 3)
	asked := w.mem.count()
	require.NoError(t, w.copyOf().Walk(t.Context()))
	require.Equal(t, asked, w.mem.count(), "no copy walks again within the hour")
	w.clock.Add(2 * time.Hour)
	require.NoError(t, w.copyOf().Walk(t.Context()))
	require.LessOrEqual(t, w.mem.count(), asked+4, "and none looks into a space twice a day")

	w.days(worker, 2)
	require.EqualValues(t, 1, worker.Counts()["versions_dropped"])
	require.Zero(t, worker.Counts()["files_purged"])
	w.days(worker, 1)
	require.EqualValues(t, 1, worker.Counts()["files_purged"])
	require.Len(t, w.mem.under(w.id(w.owner).Key("v/")), 1)
	w.days(worker, 15)
	for name, b := range w.plain(w.owner) {
		require.NotContains(t, string(b), "gone-name", name)
	}
	require.NotZero(t, worker.Counts()["snapshots"])
	require.NotZero(t, worker.Counts()["log_removed"])
	w.whole(w.owner, true)
}

// Nothing is removed before its time because one clock is wrong, or because the other cannot be asked.
func TestWalk_ClocksThatAreWrong(t *testing.T) {
	for name, c := range map[string]struct {
		other func(w *world) func(context.Context) (time.Time, error)
		fails bool
	}{
		"this one is a year ahead": {func(w *world) func(context.Context) (time.Time, error) {
			right := w.clock.Now().Add(time.Hour)
			w.clock.Add(365 * day)
			return func(context.Context) (time.Time, error) { return right, nil }
		}, false},
		"the other does not answer": {func(w *world) func(context.Context) (time.Time, error) {
			w.clock.Add(365 * day)
			return func(context.Context) (time.Time, error) { return time.Time{}, errs.New("cache_unavailable") }
		}, true},
		"the other is a year ahead": {func(w *world) func(context.Context) (time.Time, error) {
			return func(context.Context) (time.Time, error) { return w.clock.Now().Add(365 * day), nil }
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			f := w.commit(w.owner, put("a", []byte("1")))[0].File
			w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: f, Base: 1})
			before := w.mem.under("")
			w.other = c.other(w)
			err := w.copyOf().Walk(t.Context())
			require.Equal(t, c.fails, err != nil)
			require.Equal(t, before, w.mem.under(""))
		})
	}
}

// A space whose key does not open is left alone, counted and told, and not asked for again and again. The others go on.
func TestSpaceThatDoesNotOpen(t *testing.T) {
	w := newWorld(t)
	other := w.user()
	for _, u := range []string{w.owner, other} {
		w.collection(u, "a")
		for n := range 9 {
			w.add(u, "a", map[string]float32{strconv.Itoa(n): 1})
		}
	}
	h, err := space.ReadHeader(t.Context(), w.mem, w.id(w.owner))
	require.NoError(t, err)
	key := w.keys.m[h.KeySealed]
	w.keys.m[h.KeySealed] = [2]string{"short", key[1]} // it opens to what is no key
	before := w.mem.under(w.id(w.owner).Key(""))
	out := logs(t)
	worker := w.copyOf()
	w.follow(worker)
	require.EqualValues(t, 1, worker.Counts()["skipped"])
	require.Contains(t, out.String(), "muninn.index.space_skipped")
	w.follow(worker) // the merge of the other space was a commit of its own
	opened := w.keys.opened
	for range 20 {
		w.clock.Add(time.Minute)
		require.NoError(t, worker.Changed(t.Context(), message(t, map[string]any{"space": w.owner})))
		require.NoError(t, worker.Look(t.Context()))
	}
	require.Equal(t, opened, w.keys.opened)
	require.EqualValues(t, 1, worker.Counts()["skipped"])
	require.Equal(t, before, w.mem.under(w.id(w.owner).Key("")))
	w.keys.m[h.KeySealed] = key
	require.Equal(t, 1, w.segments(other, "a"))

	// It is a space like any other once its key opens.
	w.clock.Add(day)
	w.add(w.owner, "a", map[string]float32{"x": 1})
	w.follow(worker)
	require.Less(t, w.segments(w.owner, "a"), 9)
}

// A store that is away is not asked in a tight loop, and what waits is not forgotten.
func TestStoreAway_WaitsLonger(t *testing.T) {
	w := newWorld(t)
	var owners []string
	for range 30 {
		u := w.user()
		owners = append(owners, u)
		w.collection(u, "a")
		for n := range 9 {
			w.add(u, "a", map[string]float32{strconv.Itoa(n): 1})
		}
	}
	worker := w.copyOf()
	w.told(worker)
	away := 0
	w.mem.hooks(func(string, string) error { away++; return errAway }, nil)
	for range 720 { // an hour of looks
		_ = worker.Look(t.Context())
		w.clock.Add(5 * time.Second)
	}
	require.Less(t, away, 60)
	require.Greater(t, away, 5)
	w.mem.hooks(nil, nil)
	for range 200 {
		require.NoError(t, worker.Look(t.Context()))
		w.clock.Add(5 * time.Second)
	}
	for _, u := range owners[25:] {
		require.Equal(t, 1, w.segments(u, "a"), "within the longest wait")
	}
}

// No key and no state of a space stays with the service once it is done with it.
func TestNothingIsHeldAfterTheWork(t *testing.T) {
	w := newWorld(t)
	w.commit(w.owner, put("note.md", []byte("text")))
	worker := w.copyOf()
	w.follow(worker)
	opened := w.keys.opened
	require.Positive(t, opened)
	w.commit(w.owner, put("b.md", []byte("text")))
	w.follow(worker)
	require.Greater(t, w.keys.opened, opened, "it had to ask for the key again")
	held, bytes := worker.Spaces.Held()
	require.Zero(t, held)
	require.Zero(t, bytes)
}

// Messages that are not about a space are told and never come again; a cache that is away brings them back.
func TestMessages(t *testing.T) {
	w := newWorld(t)
	worker := w.copyOf()
	for _, hear := range []func(context.Context, queue.Message) error{worker.Changed, worker.Deleted} {
		for _, data := range []any{"x", map[string]any{}, map[string]any{"space": "u/x"}, map[string]any{"space": ids.New("key")}} {
			require.NoError(t, hear(t.Context(), message(t, data)))
		}
		w.cache.SetDown(true)
		require.Error(t, hear(t.Context(), message(t, map[string]any{"space": w.owner})))
		w.cache.SetDown(false)
	}
	asked := w.mem.count()
	require.NoError(t, worker.Look(t.Context()))
	require.Equal(t, asked, w.mem.count())
}

// The log and the figures say what was done with ids and numbers, and nothing that is in a space.
func TestLogsSayNothing(t *testing.T) {
	w := newWorld(t)
	out := logs(t)
	w.collection(w.owner, "path-secret")
	for n := range 12 {
		w.add(w.owner, "path-secret", map[string]float32{"item-secret-" + strconv.Itoa(n): 1})
	}
	w.add(w.owner, "path-secret", nil, "item-secret-1", "item-secret-2", "item-secret-3")
	f := w.commit(w.owner, put("note-secret.md", []byte("#tag-secret text-secret")))[0].File
	w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: f, Base: 1})
	worker := w.copyOf()
	w.follow(worker)
	w.days(worker, 40)
	object := ""
	for _, s := range w.state(w.owner).Files {
		object = s.Versions[0].Object
	}
	w.mem.objects[w.id(w.owner).Key(object)][50] ^= 1
	w.clock.Add(day)
	for n := range 12 {
		w.add(w.owner, "path-secret", map[string]float32{"item-secret-" + strconv.Itoa(n): 1})
	}
	w.follow(worker)
	remove(w, w.owner)
	require.NoError(t, worker.Deleted(t.Context(), message(t, map[string]any{"space": w.owner})))
	require.NoError(t, worker.Look(t.Context()))
	all := out.String()
	require.NotContains(t, all, "secret")
	for _, event := range []string{"muninn.index.merged", "muninn.index.retained", "muninn.index.space_removed"} {
		require.Contains(t, all, event)
	}
	require.Contains(t, all, w.owner)
	require.NotContains(t, fmt.Sprint(worker.Counts()), "secret")
	for _, v := range w.keys.m {
		require.NotContains(t, all, v[0])
	}
}

// The service stops with its context, in the middle of its work too, and does nothing before it knows the settings.
func TestRun_StopsAndWaits(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	for n := range 9 {
		w.add(w.owner, "a", map[string]float32{strconv.Itoa(n): 1})
	}
	worker := w.copyOf()
	w.told(worker)
	ready, asked := make(chan struct{}), make(chan struct{})
	var times atomic.Int64
	var twice sync.Once
	worker.Ready = func() bool {
		// By then one of the two loops had several rounds in which it could have begun.
		if times.Add(1) == 8 {
			close(asked)
		}
		select {
		case <-ready:
			return true
		default:
			return false
		}
	}
	worker.every = time.Millisecond
	merging := make(chan struct{})
	w.mem.hooks(func(op, key string) error {
		if op == "put" && strings.Contains(key, "/v/") {
			twice.Do(func() { close(merging) })
			return nil
		}
		return nil
	}, nil)
	before := w.mem.count()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { worker.Run(ctx); close(ended) }()
	<-asked
	require.Equal(t, before, w.mem.count())
	close(ready)
	<-merging
	stop()
	<-ended
	w.mem.hooks(nil, nil)
	require.Len(t, w.holds(w.owner, "a"), 9)
	w.clock.Add(time.Hour)
	next := w.copyOf()
	w.follow(next)
	require.Equal(t, 1, w.segments(w.owner, "a"))
}

func TestUnavailable(t *testing.T) {
	for err, want := range map[error]bool{errAway: true, errs.New("cache_unavailable"): true, errs.New("key_service_unavailable"): true,
		errs.New("internal_error"): false, errors.New("x"): false, sealer.ErrOpen: false} {
		require.Equal(t, want, unavailable(err), "%v", err)
	}
}
