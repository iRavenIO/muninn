package vec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// shelf is a state with files whose bytes lie in memory.
type shelf struct {
	t      testing.TB
	state  *domain.State
	mu     sync.Mutex
	bytes  map[string][]byte
	opened atomic.Int64
	cache  Cache
}

func newShelf(t testing.TB) *shelf {
	return &shelf{t: t, state: domain.NewState(), bytes: map[string][]byte{}}
}

func (s *shelf) put(path string, b []byte) *domain.File {
	s.t.Helper()
	id := ids.New(domain.FilePrefix)
	f := &domain.File{ID: id, Path: path, Kind: domain.KindVectors,
		Versions: []domain.Version{{N: 1, Object: "v/" + id + "/1", Size: int64(len(b)), At: time.Unix(0, 0)}}}
	require.NoError(s.t, s.state.Add(f))
	s.bytes[f.Versions[0].Object] = b
	return f
}

func (s *shelf) open(_ context.Context, v domain.Version) (io.ReadCloser, error) {
	s.opened.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return io.NopCloser(bytes.NewReader(s.bytes[v.Object])), nil
}

func (s *shelf) collection(path string, dimension int) Collection {
	s.t.Helper()
	c := New(dimension, "l2", time.Unix(0, 0))
	b, err := c.Encode()
	require.NoError(s.t, err)
	s.put(DescriptionPath(path), b)
	return c
}

func (s *shelf) ready(path string) *Set {
	s.t.Helper()
	got, err := s.cache.Ready(s.t.Context(), "usr_1", FolderAt(s.state, path), s.open)
	require.NoError(s.t, err)
	return got
}

func built(t *testing.T, items []Item, gone ...string) []byte {
	t.Helper()
	f, err := Build(t.Context(), items, gone)
	require.NoError(t, err)
	defer f.Close()
	b, err := io.ReadAll(f.Reader())
	require.NoError(t, err)
	return b
}

func one(t *testing.T, id string, v ...float32) Item {
	t.Helper()
	b, err := sqlbox.Vector(v, len(v))
	require.NoError(t, err)
	return Item{ID: id, Vector: b, Tags: "{}"}
}

func TestFolders(t *testing.T) {
	s := newShelf(t)
	s.collection("b/two", 1)
	s.collection("a", 1)
	s.put(".muninn/search.vec/collection.json", nil)
	for _, n := range []uint64{10, 2, 1} {
		s.put(SegmentPath("a", n, 3, int(n)), []byte("x"))
	}
	s.put("a.vec.txt", nil)
	s.put("left.vec/seg-000000000001-1-0.db", nil)
	strange := []string{"seg-1-1-0.db", "seg-000000000003-01-0.db", "seg-000000000003-1-0.db.x", "x", "seg-000000000003--1-0.db"}
	s.collection("strange", 1)
	for _, name := range strange {
		s.put("strange.vec/"+name, nil)
	}
	all := Folders(s.state)
	var paths []string
	for _, f := range all {
		paths = append(paths, f.Path)
	}
	require.Equal(t, []string{"a", "b/two", "left", "strange"}, paths)
	a := all[0]
	require.True(t, a.Live())
	require.Equal(t, []uint64{1, 2, 10}, []uint64{a.Segments[0].Number, a.Segments[1].Number, a.Segments[2].Number}, "by number")
	require.EqualValues(t, 11, a.Next())
	require.Equal(t, 3*3+1+2+10, a.Rows())
	require.Len(t, a.Files(), 4)
	require.Equal(t, domain.CollectionOf(a.File.Path), "a")
	require.True(t, a.Same(FolderAt(s.state, "a")))
	require.False(t, all[2].Live(), "without a description there is none")
	require.EqualValues(t, 1, all[1].Next())
	require.Len(t, all[3].Strange, len(strange))
	require.Len(t, all[3].Files(), len(strange)+1, "to be removed with it")
	_, err := s.cache.Ready(t.Context(), "usr_1", all[3], s.open)
	require.Equal(t, "internal_error", code(err))
	_, err = s.cache.Ready(t.Context(), "usr_1", all[2], s.open)
	require.Equal(t, "file_not_found", code(err))

	// Two segments of one number have no order, so nothing can be said of what they hold.
	s.put(SegmentPath("a", 2, 1, 0), []byte("x"))
	require.False(t, a.Same(FolderAt(s.state, "a")))
	_, err = s.cache.Ready(t.Context(), "usr_1", FolderAt(s.state, "a"), s.open)
	require.Equal(t, "internal_error", code(err))
}

func code(err error) string {
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// A description that was not written like this is not believed.
func TestDescribe_IsStrict(t *testing.T) {
	good := `{"v":1,"id":"` + ids.New("col") + `","dimension":3,"distance":"dot","embed":false,"embed_name":"","made_at":"2026-01-01T00:00:00.000Z"}`
	for name, c := range map[string]struct {
		body string
		ok   bool
	}{
		"good": {good, true}, "nothing": {"", false}, "no object": {"[]", false},
		"a newer form": {strings.Replace(good, `"v":1`, `"v":2`, 1), false}, "no dimension": {strings.Replace(good, `"dimension":3`, `"dimension":0`, 1), false},
		"too many": {strings.Replace(good, `"dimension":3`, `"dimension":4097`, 1), false}, "a distance": {strings.Replace(good, "dot", "vec", 1), false},
		"another id": {strings.Replace(good, "col_", "fil_", 1), false}, "a field more": {strings.Replace(good, `"v":1`, `"v":1,"x":1`, 1), false},
		"two": {good + good, false}, "long": {good + strings.Repeat(" ", 5000), false},
	} {
		s := newShelf(t)
		s.put(DescriptionPath("a"), []byte(c.body))
		got, err := s.cache.Describe(t.Context(), "usr_1", FolderAt(s.state, "a"), s.open)
		if !c.ok {
			require.Equal(t, "internal_error", code(err), name)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, 3, got.Dimension)
	}
}

// The bound of a segment's file, which is what memory is taken for, holds for the worst items and marks there can be.
func TestMost_IsEnough(t *testing.T) {
	long := strings.Repeat("a", MaxText)
	for _, dimension := range []int{1, 300, 450, 500, 1000, 4096} {
		for _, idLen := range []int{1, 128, 500} {
			for _, text := range []int{0, 1, 2000, MaxText} {
				var items []Item
				for i := range 500 {
					said := long[:text]
					items = append(items, Item{ID: fmt.Sprintf("%0*d", idLen+3, i*7919%500), Vector: make([]byte, 4*dimension), Text: &said, Tags: "{}"})
				}
				built(t, items) // an error if it passes the bound
			}
		}
	}
	for _, idLen := range []int{4, 60, 512} {
		var gone []string
		for i := range 20_000 {
			gone = append(gone, fmt.Sprintf("%0*d", idLen, i*7919%20_000))
		}
		built(t, nil, gone...)
	}
}

func TestSet_LastWordCounts(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1)
	add := func(n uint64, items []Item, gone ...string) {
		s.put(SegmentPath("a", n, len(items), len(gone)), built(t, items, gone...))
	}
	add(1, []Item{one(t, "x", 1), one(t, "y", 2), one(t, "z", 3)})
	add(2, []Item{one(t, "x", 5)}, "y", "never")
	add(3, []Item{one(t, "y", 7)}, "z")
	set := s.ready("a")
	require.NoError(t, set.Load(t.Context()))
	require.Equal(t, 2, set.Count())
	require.Equal(t, []bool{true, true, false, false, false}, set.There([]string{"x", "y", "z", "never", "nobody"}))
	to, err := sqlbox.Vector([]float32{0}, 1)
	require.NoError(t, err)
	hits, err := set.Nearest(t.Context(), to, 10, nil)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	require.Equal(t, "x", hits[0].ID)
	require.Equal(t, 5.0, hits[0].Distance)
	require.Equal(t, 7.0, hits[1].Distance)
	require.Equal(t, "a.vec/seg-000000000004-2-1.db", set.Path(0, 2, 1))
	require.Equal(t, "a.vec/seg-000000000006-0-3.db", set.Path(2, 0, 3))
	require.Equal(t, "a.vec/"+domain.LongestSegment, SegmentPath("a", 999999999999, 999999999, 999999999))

	// What is known is not read again, and a segment without anything alive is not read at all.
	before := s.opened.Load()
	again := s.ready("a")
	require.EqualValues(t, again.Folder.Rows()*rowBytes, again.LoadNeed())
	require.NoError(t, again.Load(t.Context()))
	require.Equal(t, 2, again.Count())
	require.Equal(t, before, s.opened.Load())
	_, err = again.Nearest(t.Context(), to, 10, nil)
	require.NoError(t, err)
	require.Equal(t, before+2, s.opened.Load(), "the first segment holds nothing any more")
	// Another space that would have an object of this name gets nothing of it.
	other, err := s.cache.Ready(t.Context(), "usr_2", FolderAt(s.state, "a"), s.open)
	require.NoError(t, err)
	require.Greater(t, other.LoadNeed(), again.LoadNeed())
}

// A segment that is not what its name says is not half believed.
func TestSet_BrokenSegment(t *testing.T) {
	table := func(insert string) []byte {
		f := sqlbox.New()
		defer f.Close()
		d, err := sqlbox.OpenFill(t.Context(), f, 1<<20)
		require.NoError(t, err)
		require.NoError(t, d.Fill(t.Context(), createItem, insert, func(yield func([]any) bool) { yield([]any{"a"}) }))
		d.Close()
		b, err := io.ReadAll(f.Reader())
		require.NoError(t, err)
		return b
	}
	good := built(t, []Item{one(t, "a", 1), one(t, "b", 1)}, "c")
	to := make([]byte, 4)
	for name, c := range map[string]struct {
		items, marks int
		body         []byte
	}{
		"no file": {2, 1, []byte("x")}, "nothing": {2, 1, nil}, "fewer rows": {3, 1, good}, "more rows": {1, 1, good}, "more items": {3, 0, good},
		"no marks": {2, 0, good}, "cut": {2, 1, good[:4096]}, "another table": {1, 0, table("INSERT INTO item (rowid, id, vector) VALUES (5, ?1, x'00000000')")},
		"another length":     {1, 0, table("INSERT INTO item (id, vector) VALUES (?1, x'0000000000000000')")},
		"tags that are none": {1, 0, table("INSERT INTO item (id, vector, tags) VALUES (?1, x'00000000', '{')")},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShelf(t)
			s.collection("a", 1)
			s.put(SegmentPath("a", 1, c.items, c.marks), c.body)
			_, err := s.ready("a").Nearest(t.Context(), to, 3, nil)
			require.Equal(t, "internal_error", code(err), "%v", err)
		})
	}
	s := newShelf(t)
	s.collection("a", 1)
	s.put(SegmentPath("a", 1, 2, 1), good)
	hits, err := s.ready("a").Nearest(t.Context(), to, 3, nil)
	require.NoError(t, err)
	require.Len(t, hits, 2)
}

// The segments are read side by side, never more than the width, and the first error ends it once all have stopped.
func TestSet_Width(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1)
	for n := range 20 {
		s.put(SegmentPath("a", uint64(n+1), 1, 0), built(t, []Item{one(t, fmt.Sprint(n), 1)}))
	}
	set := s.ready("a")
	require.Equal(t, 1, set.WidthWithin(0), "one always")
	require.Equal(t, atOnce, set.WidthWithin(1<<40))
	set.Width = set.WidthWithin(set.Memory(3))
	require.Equal(t, 3, set.Width)
	var now, most atomic.Int64
	all := make([]int, 20)
	for i := range all {
		all[i] = i
	}
	var together sync.WaitGroup
	together.Add(3)
	require.NoError(t, set.each(t.Context(), all, func(_ context.Context, i int) error {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		if i < 3 {
			together.Done()
			together.Wait() // these three are there at one time
		}
		return nil
	}))
	require.EqualValues(t, 3, most.Load())

	bad := errors.New("bad")
	var done atomic.Int64
	err := set.each(t.Context(), all, func(ctx context.Context, i int) error {
		defer done.Add(1)
		if i == 1 {
			return bad
		}
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, bad)
	require.LessOrEqual(t, done.Load(), int64(4))
	err = set.each(t.Context(), all, func(context.Context, int) error { panic("words") })
	require.Equal(t, "internal_error", code(err))
	require.NotContains(t, err.Error(), "words")
}

func TestCache_IsBounded(t *testing.T) {
	c := Cache{most: 3000}
	for i := range 10 {
		c.put(fmt.Sprint(i), i, 700)
		_, _ = c.get("0") // the first stays in use
	}
	require.LessOrEqual(t, c.used, int64(3000))
	_, first := c.get("0")
	_, second := c.get("1")
	_, last := c.get("9")
	require.Equal(t, []bool{true, false, true}, []bool{first, second, last})
	require.Len(t, c.by, c.order.Len())
	c.put("large", 0, 5000)
	_, ok := c.get("large")
	require.False(t, ok)
	c.Forget()
	require.Zero(t, c.used)
	_, ok = c.get("0")
	require.False(t, ok)
}
