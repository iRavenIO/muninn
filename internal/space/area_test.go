package space

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"

	"github.com/iRavenIO/muninn/internal/space/areatest"
)

func area(t *testing.T) (*AreaWriter, *areatest.Store) {
	t.Helper()
	w := newWorld(t, true)
	sp := w.space()
	s := &areatest.Store{Now: w.clock.Now}
	sp.s.Areas, sp.s.AreaBytes = s, func() int64 { return 1 << 30 }
	sp.s.Cache = &summing{Client: sp.s.Cache}
	return sp.AreaWriter(), s
}

// summing does in one step what the script of the sum does in the real cache.
type summing struct {
	cache.Client
	mu sync.Mutex
}

func (s *summing) Run(ctx context.Context, _ *cache.Script, keys []string, args ...any) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, found, err := s.Get(ctx, keys[0])
	if err != nil || !found {
		return nil, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil, err
	}
	return nil, s.Set(ctx, keys[0], strconv.FormatInt(n+args[0].(int64), 10), sumFor)
}

func (w *AreaWriter) puts(t *testing.T, key, body string) string {
	t.Helper()
	tag, put, err := w.Put(t.Context(), key, Head{Headers: map[string]string{"Content-Type": "text/plain"}}, strings.NewReader(body), int64(len(body)), false)
	require.NoError(t, err, key)
	require.True(t, put)
	return tag
}

func (w *AreaWriter) gets(t *testing.T, key string, from, to int64) string {
	t.Helper()
	o, err := w.Open(t.Context(), key)
	require.NoError(t, err, key)
	defer func() { _ = o.Close() }()
	require.Equal(t, key, o.Key)
	if to < 0 {
		to = o.Size
	}
	r, err := o.Range(from, to)
	require.NoError(t, err)
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}

func TestArea_InAndOut(t *testing.T) {
	w, s := area(t)
	long := strings.Repeat("0123456789abcdef", 200_000) // over three pieces
	for key, body := range map[string]string{"a": "", "a/b": "one", "ü n/ï+=&": "two", strings.Repeat("k", MostKey): "long", "big": long} {
		w.puts(t, key, body)
		require.Equal(t, body, w.gets(t, key, 0, -1), key)
	}
	for _, r := range [][2]int64{{0, 1}, {1<<20 - 4097, 1<<20 - 4095}, {1 << 20, 2<<20 + 5}, {int64(len(long)) - 1, int64(len(long))}, {5, 5}} {
		require.Equal(t, long[r[0]:r[1]], w.gets(t, "big", r[0], r[1]), r)
	}
	// Nothing of a key can be read below, and the area lies under the prefix of the space.
	for _, k := range s.Keys("") {
		require.True(t, strings.HasPrefix(k, w.sp.id.Key("s3/")), k)
		for _, part := range []string{"big", "kkkk", "ü"} {
			require.NotContains(t, strings.TrimPrefix(k, w.sp.id.Key("")), part)
		}
		b, err := s.Get(t.Context(), k)
		require.NoError(t, err)
		raw, err := io.ReadAll(b)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "text/plain")
	}
	before := w.puts(t, "a/b", "three")
	require.Contains(t, before, "-")
	require.NotEqual(t, before, w.puts(t, "a/b", "three"), "each put has another ETag")

	require.NoError(t, w.Delete(t.Context(), "a"))
	require.NoError(t, w.Delete(t.Context(), "a"))
	_, err := w.Open(t.Context(), "a")
	require.True(t, errs.Is(err, "not_found"))
	require.Equal(t, "three", w.gets(t, "a/b", 0, -1))
}

func TestArea_Keys(t *testing.T) {
	w, _ := area(t)
	for _, key := range []string{"", "/a", "a/", "a//b", ".", "a/../b", "\xff", strings.Repeat("k", MostKey+1)} {
		_, err := w.Open(t.Context(), key)
		require.ErrorIs(t, err, ErrAreaKey, key)
	}
	_, _, err := w.Put(t.Context(), strings.Repeat("a/", 60)+"a", Head{}, strings.NewReader(""), 0, false)
	require.ErrorIs(t, err, ErrAreaLong)
	_, _, err = w.Put(t.Context(), "a", Head{Meta: map[string]string{"x": strings.Repeat("x", 4096)}}, strings.NewReader(""), 0, false)
	require.ErrorIs(t, err, ErrHead)
}

// A body that turns out wrong at its very end leaves what was there.
func TestArea_AFaultOfTheBody(t *testing.T) {
	w, _ := area(t)
	w.puts(t, "a", "before")
	wrong := errors.New("the sum is wrong")
	_, put, err := w.Put(t.Context(), "a", Head{}, io.MultiReader(strings.NewReader("after"), failing{wrong}), 5, false)
	require.ErrorIs(t, err, wrong)
	require.False(t, put)
	require.Equal(t, "before", w.gets(t, "a", 0, -1))
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

func TestArea_OneOfAHundredPutsIfAbsent(t *testing.T) {
	w, _ := area(t)
	var won atomic.Int64
	var all sync.WaitGroup
	for range 100 {
		all.Go(func() {
			if _, put, err := w.Put(t.Context(), "lock", Head{}, strings.NewReader("x"), 1, true); err == nil && put {
				won.Add(1)
			}
		})
	}
	all.Wait()
	require.EqualValues(t, 1, won.Load())
	w.sp.s.Conditional = func() bool { return false }
	_, _, err := w.Put(t.Context(), "lock", Head{}, strings.NewReader("x"), 1, true)
	require.ErrorIs(t, err, ErrCondition)
}

func TestArea_Full(t *testing.T) {
	w, _ := area(t)
	w.sp.s.AreaBytes = func() int64 { return 20_000 }
	body := bytes.Repeat([]byte("x"), 9_000)
	put := func(key string) error {
		_, _, err := w.Put(t.Context(), key, Head{}, bytes.NewReader(body), int64(len(body)), false)
		return err
	}
	require.NoError(t, put("a"))
	require.True(t, errs.Is(put("b"), "space_full"))
	require.NoError(t, w.Delete(t.Context(), "a"))
	require.NoError(t, put("b"), "it counts before it refuses")
}

// The list of the area is compared with one that is made the plain way, for keys that stand in every order to each other.
func TestArea_List(t *testing.T) {
	w, _ := area(t)
	long := strings.Repeat("l", 300)
	keys := []string{"a", "a.txt", "a/1", "a/2", "a/b/c", "a/b.c", "a0", "b/" + long + "/x", "b/" + long + "/y", "b/" + long, "b/z", "ä", "Z", "a b/c", "c/d/e/f/g"}
	random := rand.New(rand.NewPCG(1, 2))
	for range 120 {
		var parts []string
		for range 1 + random.IntN(4) {
			parts = append(parts, string("ab.-/"[random.IntN(4)])+string(rune('a'+random.IntN(5))))
		}
		keys = append(keys, strings.Join(parts, "/"))
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	for _, k := range keys {
		w.puts(t, k, k)
	}
	for _, prefix := range []string{"", "a", "a/", "a/b", "b/", "b/" + long + "/", "b/l", "c/d/", "none/", "-", "a//", "/"} {
		for _, folders := range []bool{false, true} {
			var want []string
			for _, k := range keys {
				if !strings.HasPrefix(k, prefix) {
					continue
				}
				if i := strings.IndexByte(k[len(prefix):], '/'); folders && i >= 0 {
					k = k[:len(prefix)+i+1]
				}
				if len(want) == 0 || want[len(want)-1] != k {
					want = append(want, k)
				}
			}
			for _, most := range []int{1, 7, 1000} {
				var got []string
				after := ""
				for more := true; more; {
					p, err := w.List(t.Context(), prefix, folders, after, most)
					require.NoError(t, err)
					page := slices.Clone(p.Folders)
					for _, o := range p.Objects {
						page = append(page, o.Key)
						require.EqualValues(t, len(o.Key), o.Size)
						require.NotEmpty(t, o.ETag)
					}
					slices.Sort(page)
					require.LessOrEqual(t, len(page), most)
					got = append(got, page...)
					more, after = p.More, p.Last
				}
				require.Equal(t, want, got, "%q %v %d", prefix, folders, most)
			}
		}
	}
	p, err := w.List(t.Context(), "a/", false, "a/b.c", 2)
	require.NoError(t, err)
	require.Equal(t, "a/b/c", p.Objects[0].Key)
}
