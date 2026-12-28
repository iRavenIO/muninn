package vec

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/stretchr/testify/require"
)

// loaded is the collection with every id known.
func (s *shelf) loaded(path string) *Set {
	s.t.Helper()
	set := s.ready(path)
	require.NoError(s.t, set.Load(s.t.Context()))
	return set
}

// segmentOf puts one more segment.
func (s *shelf) segmentOf(t *testing.T, path string, items []Item, gone ...string) {
	t.Helper()
	next := FolderAt(s.state, path).Next()
	s.put(SegmentPath(path, next, len(items), len(gone)), built(t, items, gone...))
}

func (s *shelf) take(f *domain.File) {
	delete(s.state.Files, f.ID)
	delete(s.state.ByPath, f.Path)
	for _, v := range f.Versions {
		delete(s.bytes, v.Object)
	}
}

// merge does to the shelf what the commit of a merge does to a space.
func (s *shelf) merge(t *testing.T, path string, w Window) Merged {
	t.Helper()
	m, err := s.loaded(path).Merge(t.Context(), w)
	require.NoError(t, err)
	require.Len(t, m.Replaced, w.To-w.From+1)
	for _, f := range m.Replaced {
		s.take(f)
	}
	if m.File != nil {
		b, err := io.ReadAll(m.File.Reader())
		require.NoError(t, err)
		m.File.Close()
		s.put(m.Path, b)
	}
	return m
}

func answers(t *testing.T, set *Set, to float32) []string {
	t.Helper()
	b, err := sqlbox.Vector([]float32{to}, 1)
	require.NoError(t, err)
	set.Width = 1
	hits, err := set.Nearest(t.Context(), b, 1000, nil)
	require.NoError(t, err)
	var out []string
	for _, h := range hits {
		text := "none"
		if h.Text != nil {
			text = *h.Text
		}
		out = append(out, fmt.Sprintf("%s %v %s %s", h.ID, h.Distance, text, h.Tags))
	}
	return out
}

func names2(w Window, ok bool) string { return fmt.Sprint(w.From, w.To, ok) }

// holding is a folder of segments with these many rows, whose files are nowhere.
func holding(rows ...int) Folder {
	f := Folder{Path: "a"}
	for i, n := range rows {
		f.Segments = append(f.Segments, Segment{Number: uint64(i + 1), Items: n,
			File: &domain.File{Versions: []domain.Version{{Size: int64(n) * 100}}}})
	}
	return f
}

func many(count, rows int) []int {
	out := make([]int, count)
	for i := range out {
		out[i] = rows
	}
	return out
}

func TestCrowded(t *testing.T) {
	b := Bounds{Rows: 100, Bytes: 1 << 20}
	for name, c := range map[string]struct {
		rows  []int
		bytes int64
		want  string
	}{
		"eight small ones stay":            {many(8, 1), 0, "0 0 false"},
		"the ninth merges them":            {many(9, 1), 0, "0 8 true"},
		"half of the rows is not small":    {many(20, 50), 0, "0 0 false"},
		"large ones are left alone":        {append(many(30, 100), many(9, 1)...), 0, "30 38 true"},
		"what was merged waits for others": {append([]int{40}, many(8, 1)...), 0, "1 8 true"},
		"no more rows than one may have":   {many(9, 30), 0, "0 2 true"},
		"no more bytes than one may have":  {many(12, 1), 450, "0 3 true"},
		"no more files than a commit":      {many(300, 0), 0, "0 98 true"},
		"nothing fits":                     {many(9, 30), 100, "0 0 false"},
		"half of the bytes is not small":   {append(many(20, 15), 1, 1), 3000, "0 0 false"},
	} {
		t.Run(name, func(t *testing.T) {
			b := b
			if c.bytes > 0 {
				b.Bytes = c.bytes
			}
			require.Equal(t, c.want, names2(holding(c.rows...).Crowded(b)))
		})
	}
}

// However items come, merging ends, and a merge is not made for every one of them.
func TestCrowded_Ends(t *testing.T) {
	t.Run("full by rows", func(t *testing.T) { ends(t, Bounds{Rows: 500, Bytes: 1 << 30}) })
	// Long vectors: 500 rows of 100 bytes fill a segment long before it has half of the rows it may have.
	t.Run("full by bytes", func(t *testing.T) { ends(t, Bounds{Rows: 5000, Bytes: 500 * 100}) })
}

func ends(t *testing.T, b Bounds) {
	t.Helper()
	var rows []int
	merges, moved := 0, 0
	for range 3000 {
		rows = append(rows, 1)
		for {
			w, ok := holding(rows...).Crowded(b)
			if !ok {
				break
			}
			require.Greater(t, w.To, w.From)
			sum := 0
			for _, n := range rows[w.From : w.To+1] {
				sum += n
			}
			require.LessOrEqual(t, sum, b.Rows)
			rows = slices.Replace(rows, w.From, w.To+1, sum)
			merges, moved = merges+1, moved+sum
		}
		require.LessOrEqual(t, len(rows), 8+3000/250)
	}
	t.Logf("%d merges moved %d rows", merges, moved)
	require.Less(t, merges, 1100)
	require.Less(t, moved, 3000*20, "a row is written again only so often")
}

// Whatever was put, replaced and deleted, and whichever neighbours are merged: the answers stay the same, also when a
// later segment speaks of an id again.
func TestMerge_AnswersUnchanged(t *testing.T) {
	r := rand.New(rand.NewPCG(rand.Uint64(), 7))
	for round := range 30 {
		s := newShelf(t)
		s.collection("a", 1)
		for range 4 + r.IntN(12) {
			var items []Item
			var gone []string
			for n := range 12 {
				id := strconv.Itoa(n)
				switch r.IntN(5) {
				case 0:
					it := one(t, id, float32(r.IntN(100)))
					if r.IntN(2) == 0 {
						text := "text " + strconv.Itoa(r.IntN(100))
						it.Text, it.Tags = &text, `{"n":`+strconv.Itoa(r.IntN(9))+`}`
					}
					items = append(items, it)
				case 1:
					gone = append(gone, id)
				}
			}
			if len(items)+len(gone) > 0 {
				s.segmentOf(t, "a", items, gone...)
			}
		}
		for range 6 {
			set := s.loaded("a")
			n := len(set.Folder.Segments)
			if n == 0 {
				break
			}
			before, rows := answers(t, set, 50), set.Folder.Rows()
			from := r.IntN(n)
			m := s.merge(t, "a", Window{from, min(n-1, from+r.IntN(4))})
			after := s.loaded("a")
			require.Equal(t, before, answers(t, after, 50), "round %d", round)
			require.Equal(t, rows-m.Dropped, after.Folder.Rows())
		}
		// All of it: what is left is the items alone.
		if set := s.loaded("a"); len(set.Folder.Segments) > 0 {
			before := answers(t, set, 50)
			m := s.merge(t, "a", Window{0, len(set.Folder.Segments) - 1})
			require.Zero(t, m.Marks)
			require.Len(t, before, m.Items)
			require.Equal(t, before, answers(t, s.loaded("a"), 50))
			dead, _ := s.loaded("a").Dead()
			require.Zero(t, dead)
		}
	}
}

// A deleted item is in no file any more, a mark that still hides an older one stays, and one that hides nothing goes.
func TestMerge_WhatIsGoneIsGone(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1)
	secret := "a text to be forgotten"
	it := one(t, "gone-id", 12345.678)
	it.Text, it.Tags = &secret, `{"tag":"forgotten-tag"}`
	s.segmentOf(t, "a", []Item{it, one(t, "x", 1)})
	s.segmentOf(t, "a", []Item{one(t, "y", 2)}, "gone-id")
	s.segmentOf(t, "a", []Item{one(t, "z", 3)}, "x")
	dead, worst := s.loaded("a").Dead()
	require.Equal(t, 2, dead)
	require.Equal(t, Window{0, 0}, worst)

	m := s.merge(t, "a", Window{1, 2})
	require.Equal(t, 2, m.Marks, "the first segment still has both items")
	require.Equal(t, "a.vec/seg-000000000003-2-2.db", m.Path, "the place of the last one")
	require.Len(t, answers(t, s.loaded("a"), 0), 2)

	m = s.merge(t, "a", Window{0, 0})
	require.Nil(t, m.File, "nothing of it is needed")
	require.Equal(t, 2, m.Dropped)
	dead, worst = s.loaded("a").Dead()
	require.Equal(t, 2, dead, "now the marks hide nothing")
	m = s.merge(t, "a", worst)
	require.Equal(t, 0, m.Marks)
	require.Len(t, answers(t, s.loaded("a"), 0), 2)

	var vector bytes.Buffer
	require.NoError(t, binary.Write(&vector, binary.LittleEndian, float32(12345.678)))
	for object, b := range s.bytes {
		for _, part := range []string{"gone-id", secret, "forgotten-tag", vector.String()} {
			require.NotContains(t, string(b), part, object)
		}
	}
}

// A segment without a row is what a deletion leaves that matched nothing. It says nothing, and merges take it away.
func TestMerge_SegmentsWithoutARow(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1)
	s.segmentOf(t, "a", []Item{one(t, "x", 1)})
	for range manySmall {
		s.segmentOf(t, "a", nil)
	}
	set := s.loaded("a")
	before := answers(t, set, 0)
	require.Len(t, before, 1)
	dead, _ := set.Dead()
	require.Zero(t, dead)
	w, crowded := set.Folder.Crowded(Bounds{Rows: 1000, Bytes: 1 << 20})
	require.True(t, crowded)
	require.Equal(t, Window{0, manySmall}, w)

	m := s.merge(t, "a", Window{1, manySmall})
	require.Nil(t, m.File, "nothing of them is needed")
	require.Len(t, m.Replaced, manySmall)
	after := s.loaded("a")
	require.Len(t, after.Folder.Segments, 1)
	require.Equal(t, before, answers(t, after, 0))
}

// The writer learns of a failed read by its context alone, which ends after the error is kept: were the rows ended
// before, it could put its own finding in the place of the reader's.
func TestMerge_ReadersErrorWins(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1)
	set := s.loaded("a")
	failed := errors.New("failed")
	started, ended := make(chan struct{}), false
	err := set.piped(t.Context(),
		// It fails only when the writer runs: else the writer would not be started at all.
		func(context.Context, chan<- []any) error { <-started; return failed },
		func(ctx context.Context, from <-chan []any) error {
			close(started)
			<-ctx.Done()
			select {
			case _, more := <-from:
				ended = !more
			default:
			}
			return ctx.Err()
		})
	require.ErrorIs(t, err, failed)
	require.False(t, ended, "the writer saw the end of the rows")
}

// A writer that waits for rows ends when the merge is stopped, and leaves no memory in use.
func TestMerge_WriterStops(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1)
	s.segmentOf(t, "a", []Item{one(t, "x", 1)})
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	file := sqlbox.New()
	defer file.Close()
	err := s.loaded("a").fill(ctx, Window{0, 0}, file, make(chan []any), 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	file.Close()
	require.Zero(t, sqlbox.InUse(), "no memory is left behind")
}

// A segment that is not what it was, a store that fails and a caller that stops end the merge, and give no file.
func TestMerge_Refused(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1)
	s.segmentOf(t, "a", []Item{one(t, "x", 1), one(t, "y", 1)})
	s.segmentOf(t, "a", []Item{one(t, "x", 2)})
	other := built(t, []Item{one(t, "q", 1)})
	set := s.loaded("a")
	whole := s.bytes[set.Folder.Segments[1].File.Versions[0].Object]
	for name, b := range map[string][]byte{"another segment": other, "cut": whole[:len(whole)/2], "none": nil} {
		s.bytes[set.Folder.Segments[1].File.Versions[0].Object] = b
		m, err := set.Merge(t.Context(), Window{0, 1})
		require.Equal(t, "internal_error", code(err), name)
		require.Nil(t, m.File, name)
	}
	s.bytes[set.Folder.Segments[1].File.Versions[0].Object] = whole
	away := errors.New("away")
	open := set.Open
	opened := 0
	set.Open = func(ctx context.Context, v domain.Version) (io.ReadCloser, error) {
		if opened++; opened == 2 {
			return nil, away
		}
		return open(ctx, v)
	}
	m, err := set.Merge(t.Context(), Window{0, 1})
	require.ErrorIs(t, err, away)
	require.Nil(t, m.File)
	set.Open = open
	ctx, stop := context.WithCancel(t.Context())
	stop()
	m, err = set.Merge(ctx, Window{0, 1})
	require.Error(t, err)
	require.Nil(t, m.File)
	require.Zero(t, sqlbox.InUse(), "no memory is left behind")
}

// What a merge is said to take is no less than what lies in memory at once, and it never holds all of its segments.
func TestMerge_IsBounded(t *testing.T) {
	s := newShelf(t)
	s.collection("a", 1024)
	v := make([]float32, 1024)
	for range 40 {
		var items []Item
		for n := range 20 {
			items = append(items, one(t, strconv.Itoa(len(s.bytes))+"-"+strconv.Itoa(n), v...))
		}
		s.segmentOf(t, "a", items)
	}
	set := s.loaded("a")
	w := Window{0, 39}
	var most int64
	set.Loaded = func() { most = max(most, sqlbox.InUse()) }
	m, err := set.Merge(t.Context(), w)
	require.NoError(t, err)
	defer m.File.Close()
	require.Equal(t, 800, m.Items)
	require.LessOrEqual(t, m.File.Size(), set.Folder.Bytes()*3/2)
	t.Logf("%d KB of %d KB, the files %d KB", most>>10, set.MergeNeed(w)>>10, set.Folder.Bytes()>>10)
	require.LessOrEqual(t, most, set.MergeNeed(w))
	require.Less(t, most, 2*set.Folder.Bytes(), "one segment at a time beside the new one")
}
