package index

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/stretchr/testify/require"
)

// Whatever is put, replaced and deleted while the service works, the answers are those of a plain list of the items.
// The segments stay few, and in the end no dead row is left.
func TestMerge_AnswersUnchanged(t *testing.T) {
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(seed, 1))
	w := newWorld(t)
	w.bounds.Rows = 30
	w.collection(w.owner, "a")
	worker, want := w.copyOf(), map[string]float32{}
	for round := range 150 {
		items := map[string]float32{}
		var gone []string
		for range 1 + r.IntN(4) {
			id := strconv.Itoa(r.IntN(60))
			if _, there := items[id]; there {
				continue
			}
			if _, there := want[id]; there && r.IntN(2) == 0 {
				gone = append(gone, id)
				delete(want, id)
			} else if !contains(gone, id) {
				items[id] = float32(r.IntN(1000))
				want[id] = items[id]
			}
		}
		if len(items)+len(gone) == 0 {
			continue
		}
		w.add(w.owner, "a", items, gone...)
		if r.IntN(3) == 0 {
			w.follow(worker)
			require.Equal(t, want, w.holds(w.owner, "a"), "round %d", round)
		}
		if r.IntN(30) == 0 {
			w.days(worker, 1)
			require.Equal(t, want, w.holds(w.owner, "a"), "round %d, a day later", round)
		}
	}
	w.follow(worker)
	require.LessOrEqual(t, w.segments(w.owner, "a"), 20)
	require.NotZero(t, worker.Counts()["merged"])
	w.days(worker, 10)
	require.Equal(t, want, w.holds(w.owner, "a"))
	require.Equal(t, len(want), vec.FolderAt(w.state(w.owner), "a").Rows(), "only what is there")
	w.whole(w.owner, true)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// A deleted item is in no object of the store any more, its vector, text and tags neither, and it never comes back.
func TestMerge_ADeletedItemIsGoneFromTheStore(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	items := map[string]float32{"the-secret": 12345.678}
	for n := range 80 {
		items[strconv.Itoa(n)] = float32(n)
	}
	w.add(w.owner, "a", items)
	w.add(w.owner, "a", nil, "the-secret")
	delete(items, "the-secret")
	var vector bytes.Buffer
	require.NoError(t, binary.Write(&vector, binary.LittleEndian, float32(12345.678)))
	found := func() (n int) {
		for _, b := range w.plain(w.owner) {
			if bytes.Contains(b, []byte("the-secret")) || bytes.Contains(b, vector.Bytes()) {
				n++
			}
		}
		return n
	}
	require.Equal(t, 2, found())
	worker := w.copyOf()
	w.follow(worker)
	w.days(worker, 1)
	require.Equal(t, items, w.holds(w.owner, "a"))
	require.Equal(t, 2, found(), "one row of 82 is not worth a merge at once")
	w.days(worker, 5)
	require.Equal(t, 2, w.segments(w.owner, "a"), "nor on any day of the first week")
	w.days(worker, 4)
	require.Zero(t, found())
	require.Equal(t, items, w.holds(w.owner, "a"))
	require.Equal(t, 1, w.segments(w.owner, "a"))
	before := w.state(w.owner).Head
	w.days(worker, 10)
	require.Equal(t, before, w.state(w.owner).Head, "there is nothing more to do")
}

// The largest number of uploads that a collection takes becomes one segment. The times go to docs/measurements.md.
func TestMerge_AsManySegmentsAsThereCanBe(t *testing.T) {
	w := newWorld(t)
	w.bounds.Rows = 5000
	w.collection(w.owner, "a")
	want := map[string]float32{}
	for n := range 999 { // one more is segments_full
		id := strconv.Itoa(n)
		want[id] = float32(n)
		w.add(w.owner, "a", map[string]float32{id: want[id]})
	}
	ask := func(what string) {
		start := time.Now()
		set := w.set(w.owner, "a")
		require.Len(t, nearest(t, set), 999)
		first := time.Since(start)
		start = time.Now()
		require.Len(t, nearest(t, set), 999)
		t.Logf("%s: %d segments, the first query %v, the next %v", what, w.segments(w.owner, "a"), first, time.Since(start))
	}
	ask("before")
	worker := w.copyOf()
	start, looks := time.Now(), 0
	for w.segments(w.owner, "a") > 1 {
		require.Less(t, looks, 5)
		w.follow(worker)
		looks++
	}
	t.Logf("merged in %v, %d looks, %v merges", time.Since(start), looks, worker.Counts()["merged"])
	ask("after")
	require.Equal(t, want, w.holds(w.owner, "a"))
}

// More than a fifth of the rows dead is not left for a week.
func TestMerge_ManyDeadRowsGoTheSameDay(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	items := map[string]float32{}
	var gone []string
	for n := range 80 {
		items[strconv.Itoa(n)] = float32(n)
		if n < 25 {
			gone = append(gone, strconv.Itoa(n))
		}
	}
	w.add(w.owner, "a", items)
	w.add(w.owner, "a", nil, gone...)
	worker := w.copyOf()
	w.days(worker, 1)
	require.Equal(t, 55, vec.FolderAt(w.state(w.owner), "a").Rows())
	require.EqualValues(t, 50, worker.Counts()["rows_dropped"])
}

// What a user writes while a merge runs is not lost, and is not overwritten.
func TestMerge_AWriteMeanwhileStays(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	want := map[string]float32{}
	for n := range 9 {
		id := strconv.Itoa(n)
		want[id] = float32(n)
		w.add(w.owner, "a", map[string]float32{id: want[id]})
	}
	worker := w.copyOf()
	w.told(worker)
	writes := 0
	w.mem.hooks(nil, func(op, key string) {
		// The new segment is stored, and its commit is not written yet.
		if op == "put" && strings.Contains(key, "/v/") && writes < 2 {
			writes++
			n := writes
			w.mem.hooks(nil, nil)
			w.add(w.owner, "a", map[string]float32{"new" + strconv.Itoa(n): 7, "0": 100 + float32(n)}, strconv.Itoa(n))
			delete(want, strconv.Itoa(n))
			want["new"+strconv.Itoa(n)], want["0"] = 7, 100+float32(n)
			w.told(worker) // the message comes while the space still waits
		}
	})
	require.NoError(t, worker.Look(t.Context()))
	w.mem.hooks(nil, nil)
	require.Equal(t, 1, writes)
	waiting, err := w.cache.SMembers(t.Context(), waitingKey)
	require.NoError(t, err)
	require.Equal(t, []string{w.owner}, waiting, "it has a commit that the work did not begin with")
	require.Equal(t, want, w.holds(w.owner, "a"))
	w.follow(worker)
	require.Less(t, w.segments(w.owner, "a"), 9)
	require.Equal(t, want, w.holds(w.owner, "a"))
}

// A merge writes nothing into a collection that is being removed, and nothing once its copy has lost the lease.
func TestMerge_EndsWithoutACommit(t *testing.T) {
	for name, meanwhile := range map[string]func(w *world){
		"the collection goes": func(w *world) {
			w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: vec.FolderAt(w.state(w.owner), "a").File.ID, Base: 1})
		},
		"the lease is lost": func(w *world) {
			require.NoError(w.t, w.cache.Del(context.Background(), cache.Key("muninn", "index", w.owner)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.collection(w.owner, "a")
			for n := range 9 {
				w.add(w.owner, "a", map[string]float32{strconv.Itoa(n): 1})
			}
			worker := w.copyOf()
			w.told(worker)
			var head uint64
			w.mem.hooks(nil, func(op, key string) {
				if op == "put" && strings.Contains(key, "/v/") && head == 0 {
					head = 1
					meanwhile(w)
					head = w.state(w.owner).Head
				}
			})
			_ = worker.Look(t.Context())
			w.mem.hooks(nil, nil)
			require.NotZero(t, head)
			require.Equal(t, head, w.state(w.owner).Head)
			require.Zero(t, worker.Counts()["merged"])
			require.Equal(t, 9, w.segments(w.owner, "a"))
		})
	}
}

// A query that began before the merge ends with the old segments; one that begins after it sees the new ones.
func TestMerge_AQueryMeanwhile(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	want := map[string]float32{}
	for n := range 9 {
		id := strconv.Itoa(n)
		want[id] = float32(n)
		w.add(w.owner, "a", map[string]float32{id: want[id]})
	}
	before := w.set(w.owner, "a")
	worker := w.copyOf()
	w.follow(worker)
	require.EqualValues(t, 1, worker.Counts()["merged"])
	require.Equal(t, 1, w.segments(w.owner, "a"))
	require.Equal(t, want, nearest(t, before))
	require.Equal(t, want, w.holds(w.owner, "a"))
	w.days(worker, 1)
	w.whole(w.owner, true)
}

// Two copies never merge one collection at once; and when the cache loses the lease in the middle, the commit of only
// one of them stands.
func TestOneCopyPerSpace(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint("the lease is lost ", lost), func(t *testing.T) {
			w := newWorld(t)
			w.collection(w.owner, "a")
			want := map[string]float32{}
			for n := range 9 {
				id := strconv.Itoa(n)
				want[id] = float32(n)
				w.add(w.owner, "a", map[string]float32{id: want[id]})
			}
			one, two := w.copyOf(), w.copyOf()
			w.told(one)
			head, second := w.state(w.owner).Head, false
			w.mem.hooks(nil, func(op, key string) {
				if op != "put" || !strings.Contains(key, "/v/") || second {
					return
				}
				second = true
				if lost {
					require.NoError(t, w.cache.Del(context.Background(), cache.Key("muninn", "index", w.owner)))
				}
				require.NoError(t, two.Look(context.Background()))
			})
			_ = one.Look(t.Context())
			w.mem.hooks(nil, nil)
			require.True(t, second)
			require.Equal(t, map[bool]float64{false: 1, true: 0}[lost], one.Counts()["merged"])
			require.Equal(t, map[bool]float64{false: 0, true: 1}[lost], two.Counts()["merged"])
			require.Equal(t, head+1, w.state(w.owner).Head, "one commit")
			require.Equal(t, want, w.holds(w.owner, "a"))
			require.Equal(t, 1, w.segments(w.owner, "a"))
			w.clock.Add(day)
			require.NoError(t, one.Walk(t.Context()))
			w.whole(w.owner, true)
		})
	}
}

// The service is stopped, or a request fails or is not answered, at every step of its work: before the new segment is
// stored, after it, after the commit, before the old ones are removed. Each time the answers are as they were, and the
// next run ends the work.
func TestIndex_AFaultAtEveryStep(t *testing.T) {
	for _, how := range []string{"fails", "is not answered", "is the last"} {
		t.Run(how, func(t *testing.T) {
			steps := 0
			for step := 1; ; step++ {
				require.Less(t, step, 400)
				if !faultAt(t, how, step) {
					break
				}
				steps = step
			}
			t.Logf("%d steps", steps)
			require.Greater(t, steps, 40)
		})
	}
}

func faultAt(t *testing.T, how string, step int) bool {
	w := newWorld(t)
	w.bounds.Rows = 12
	w.collection(w.owner, "a")
	want := map[string]float32{}
	for n := range 10 {
		id := strconv.Itoa(n)
		want[id] = float32(n)
		w.add(w.owner, "a", map[string]float32{id: want[id]})
	}
	w.add(w.owner, "a", nil, "0", "1", "2", "3")
	for n := range 4 {
		delete(want, strconv.Itoa(n))
	}
	note := w.commit(w.owner, put("note.md", []byte("#secret")))[0].File
	w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: note, Base: 1})
	w.clock.Add(31 * day)
	worker := w.copyOf()
	w.told(worker)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	n := 0
	switch how {
	case "is the last":
		w.mem.hooks(nil, func(string, string) {
			if n++; n == step {
				stop()
			}
		})
	case "fails":
		w.mem.hooks(func(string, string) error {
			if n++; n == step {
				return errAway
			}
			return nil
		}, nil)
	default:
		w.mem.hooks(nil, nil)
		w.mem.lost(func() bool { n++; return n == step })
	}
	_ = worker.Look(ctx)
	_ = worker.Walk(ctx)
	w.mem.hooks(nil, nil)
	w.mem.lost(nil)
	require.Equal(t, want, w.holds(w.owner, "a"), "%s %d", how, step)
	w.whole(w.owner, false)

	// It starts again.
	next := w.copyOf()
	for range 3 {
		w.days(next, 6)
		w.follow(next)
	}
	require.Equal(t, want, w.holds(w.owner, "a"), "%s %d", how, step)
	require.Equal(t, len(want), vec.FolderAt(w.state(w.owner), "a").Rows())
	require.NotContains(t, w.state(w.owner).Files, note)
	w.whole(w.owner, true)
	for name, b := range w.plain(w.owner) {
		require.NotContains(t, string(b), "#secret", name)
	}
	return n >= step
}

// One collection that is damaged stops no other, of its space or of another, and is not read again and again.
func TestMerge_ADamagedCollectionStopsNoOther(t *testing.T) {
	w := newWorld(t)
	other := w.user()
	for _, c := range [][2]string{{w.owner, "a"}, {w.owner, "b"}, {other, "a"}} {
		w.collection(c[0], c[1])
		for n := range 9 {
			w.add(c[0], c[1], map[string]float32{strconv.Itoa(n): 1})
		}
	}
	object := vec.FolderAt(w.state(w.owner), "a").Segments[4].File.Versions[0].Object
	w.mem.objects[w.id(w.owner).Key(object)][40] ^= 1
	worker := w.copyOf()
	w.follow(worker)
	require.Equal(t, 9, w.segments(w.owner, "a"), "nothing of it is believed, and nothing removed")
	require.Equal(t, 1, w.segments(w.owner, "b"))
	require.Equal(t, 1, w.segments(other, "a"))
	require.EqualValues(t, 1, worker.Counts()["failed"])
	reads := func() (n int) {
		w.mem.hooks(func(op, key string) error {
			if strings.HasSuffix(key, object) {
				n++
			}
			return nil
		}, nil)
		w.follow(worker)
		w.mem.hooks(nil, nil)
		return n
	}
	require.Zero(t, reads(), "it waits")
	require.EqualValues(t, 1, worker.Counts()["failed"])
}

// A merge that needs more memory than there is, is not begun; it is counted, and the rest goes on.
func TestMerge_KeepsToTheMemory(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	for n := range 9 {
		w.add(w.owner, "a", map[string]float32{strconv.Itoa(n): 1})
	}
	w.memory = 1 << 20
	worker := w.copyOf()
	w.follow(worker)
	require.Equal(t, 9, w.segments(w.owner, "a"))
	require.EqualValues(t, 1, worker.Counts()["skipped"])
	w.memory = 1 << 30
	w.clock.Add(day)
	w.add(w.owner, "a", map[string]float32{"x": 1})
	w.follow(worker)
	require.Less(t, w.segments(w.owner, "a"), 9)
}

// A window that does not fit in the memory is merged in smaller parts.
func TestMerge_InSmallerSteps(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	for n := range 9 {
		w.add(w.owner, "a", map[string]float32{strconv.Itoa(n): 1})
	}
	set := &vec.Set{Folder: vec.FolderAt(w.state(w.owner), "a")}
	window, due := set.Folder.Crowded(w.bounds)
	require.True(t, due)
	w.memory = 0
	for from := range 8 {
		w.memory = max(w.memory, set.MergeNeed(vec.Window{From: from, To: from + 1}))
	}
	require.Greater(t, set.MergeNeed(window), w.memory, "the best window does not fit")
	worker := w.copyOf()
	w.follow(worker)
	require.Less(t, w.segments(w.owner, "a"), 9)
	require.Zero(t, worker.Counts()["skipped"])
	require.Positive(t, worker.Counts()["merged"])
}

// With enough memory the window is the one that was chosen, and two segments that do not fit are said so.
func TestFitting(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	for n := range 9 {
		w.add(w.owner, "a", map[string]float32{strconv.Itoa(n): 1})
	}
	set := &vec.Set{Folder: vec.FolderAt(w.state(w.owner), "a")}
	whole := vec.Window{From: 0, To: 8}
	got, need := fitting(set, whole, w.bounds, set.MergeNeed(whole))
	require.Equal(t, whole, got)
	require.Equal(t, set.MergeNeed(whole), need)
	got, need = fitting(set, whole, w.bounds, 1)
	require.Equal(t, 1, got.To-got.From, "two segments")
	require.Greater(t, need, int64(1))

	// One byte less than the cheapest two segments take: the ids can be loaded, and no merge fits.
	least := need
	require.Greater(t, least-1, int64(9<<20), "more than the ids take")
	log := logs(t)
	w.memory = least - 1
	worker := w.copyOf()
	w.follow(worker)
	require.EqualValues(t, 1, worker.Counts()["skipped"])
	require.Zero(t, worker.Counts()["merged"])
	file := set.Folder.File.ID
	require.Regexp(t, `"muninn.index.merge_too_large".*"id":"`+file+`","count":`+strconv.FormatInt((least+1<<20-1)>>20, 10)+`\b`, log.String())
	require.Regexp(t, `"muninn.index.merge_memory".*"id":"`+file+`","count":`+strconv.FormatInt((least-1)>>20, 10)+`\b`, log.String())
}

// The cheapest two segments may lie outside the window that was chosen: they are taken before the collection is left.
func TestFitting_APairOutsideTheWindow(t *testing.T) {
	var f vec.Folder
	for _, size := range []int64{1 << 10, 1 << 10, 4 << 20, 1 << 20, 1 << 20, 1 << 20} {
		f.Segments = append(f.Segments, vec.Segment{Items: 10, File: &domain.File{Versions: []domain.Version{{Size: size}}}})
	}
	set, bounds := &vec.Set{Folder: f}, vec.Bounds{Rows: 100, Bytes: 16 << 20}
	outside := vec.Window{From: 0, To: 1}
	got, need := fitting(set, vec.Window{From: 2, To: 5}, bounds, set.MergeNeed(outside))
	require.Equal(t, outside, got)
	require.Equal(t, set.MergeNeed(outside), need)
	// A segment that is written anew for its dead rows stays one.
	one := vec.Window{From: 2, To: 2}
	got, need = fitting(set, one, bounds, 1)
	require.Equal(t, one, got)
	require.Equal(t, set.MergeNeed(one), need)
}

// What a removal of a collection left behind goes, but not a collection that is there, nor one whose removal runs.
func TestLeftovers_AreRemoved(t *testing.T) {
	w := newWorld(t)
	w.collection(w.owner, "a")
	w.collection(w.owner, "b")
	for n := range 3 {
		w.add(w.owner, "a", map[string]float32{strconv.Itoa(n): 1})
		w.add(w.owner, "b", map[string]float32{strconv.Itoa(n): 1})
	}
	f := vec.FolderAt(w.state(w.owner), "a").File
	w.commit(w.owner, space.Change{Op: domain.OpDelete, FileID: f.ID, Base: 1})
	worker := w.copyOf()
	require.NoError(t, worker.Walk(t.Context()))
	require.Len(t, vec.FolderAt(w.state(w.owner), "a").Files(), 4, "it was put there a moment ago")
	w.days(worker, 1)
	require.Empty(t, vec.FolderAt(w.state(w.owner), "a").Files())
	require.Len(t, w.holds(w.owner, "b"), 3)
	w.whole(w.owner, true)
}
