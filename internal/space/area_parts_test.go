package space

import (
	"bytes"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/muninn/internal/space/areatest"
)

func (w *AreaWriter) part(t *testing.T, key, id string, number int, b []byte) Part {
	t.Helper()
	tag, err := w.PutPart(t.Context(), key, id, number, bytes.NewReader(b), int64(len(b)))
	require.NoError(t, err)
	return Part{Number: number, ETag: tag}
}

func (w *AreaWriter) begin(t *testing.T, key string) string {
	t.Helper()
	id, err := w.Begin(t.Context(), key, Head{Headers: map[string]string{"Content-Type": "text/plain"}})
	require.NoError(t, err)
	return id
}

func (w *AreaWriter) done(t *testing.T, key, id string, parts ...Part) {
	t.Helper()
	_, _, put, err := w.Complete(t.Context(), key, id, parts, -1, false)
	require.NoError(t, err)
	require.True(t, put)
}

func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{byte(n)}).Read(b)
	return b
}

func (w *AreaWriter) below(s *areatest.Store, dir string) []string { return s.Keys(w.sp.id.Key(dir)) }

func TestArea_Parts(t *testing.T) {
	w, s := area(t)
	w.puts(t, "a/big", "before")
	id := w.begin(t, "a/big")
	one, two, three := noise(LeastPart), noise(LeastPart+12345), noise(77)
	w.part(t, "a/big", id, 7, noise(LeastPart+1)) // sent again below
	p3 := w.part(t, "a/big", id, 9, three)
	p2 := w.part(t, "a/big", id, 7, two)
	p1 := w.part(t, "a/big", id, 1, one)
	w.part(t, "a/big", id, 8, noise(10)) // never named

	open, err := w.Uploads(t.Context(), "a/")
	require.NoError(t, err)
	require.Len(t, open, 1)
	require.Equal(t, []string{"a/big", id}, []string{open[0].Key, open[0].ID})
	parts, err := w.Parts(t.Context(), "a/big", id)
	require.NoError(t, err)
	require.Len(t, parts, 4)
	require.Equal(t, p2.ETag, parts[1].ETag, "the newest of a number")
	require.EqualValues(t, len(two), parts[1].Size)
	require.Equal(t, "before", w.gets(t, "a/big", 0, -1))

	w.done(t, "a/big", id, p1, p2, p3)
	whole := string(one) + string(two) + string(three)
	require.True(t, whole == w.gets(t, "a/big", 0, -1))
	edge, end := int64(len(one)), int64(len(whole))
	for _, r := range [][2]int64{{0, 1}, {edge - 3, edge + 3}, {edge, edge + 1}, {edge - 1, edge}, {5, end - 5}, {end - 100, end}, {end - 1, end}} {
		require.True(t, whole[r[0]:r[1]] == w.gets(t, "a/big", r[0], r[1]), r)
	}
	require.Len(t, w.below(s, partsDir), 4, "three parts and their list")
	require.Empty(t, w.below(s, openDir))

	w.puts(t, "a/b", "x")
	p, err := w.List(t.Context(), "a/", true, "", 10)
	require.NoError(t, err)
	require.Len(t, p.Objects, 2)
	require.Equal(t, "a/big", p.Objects[1].Key)
	require.Equal(t, end, p.Objects[1].Size)
	o, err := w.Open(t.Context(), "a/big")
	require.NoError(t, err)
	require.Equal(t, o.ETag, p.Objects[1].ETag)
	require.Equal(t, "text/plain", o.Head.Headers["Content-Type"])
	require.NoError(t, o.Close())

	// An answer that was lost is given again, and what comes too late finds no upload.
	w.done(t, "a/big", id, p1, p2, p3)
	_, err = w.PutPart(t.Context(), "a/big", id, 1, strings.NewReader("x"), 1)
	require.ErrorIs(t, err, ErrNoUpload)
	require.ErrorIs(t, w.Abort(t.Context(), "a/big", id), ErrNoUpload)
	require.True(t, whole == w.gets(t, "a/big", 0, -1))

	// Nothing of it stays behind a put, another upload or a delete.
	second := w.begin(t, "a/big")
	w.done(t, "a/big", second, w.part(t, "a/big", second, 1, []byte("small")))
	require.Equal(t, "small", w.gets(t, "a/big", 0, -1))
	require.Len(t, w.below(s, partsDir), 2)
	w.puts(t, "a/big", "plain")
	require.Empty(t, w.below(s, partsDir))
	third := w.begin(t, "a/big")
	w.done(t, "a/big", third, w.part(t, "a/big", third, 1, nil))
	require.Empty(t, w.gets(t, "a/big", 0, -1))
	require.NoError(t, w.Delete(t.Context(), "a/big"))
	require.Empty(t, w.below(s, partsDir))
}

func TestArea_PartsThatAreRefused(t *testing.T) {
	w, s := area(t)
	id := w.begin(t, "a")
	small, last := w.part(t, "a", id, 1, []byte("x")), w.part(t, "a", id, 2, []byte("y"))
	for want, named := range map[error][]Part{ErrPartSmall: {small, last}, ErrPartOrder: {last, small}, ErrPart: {{Number: 1, ETag: last.ETag}}} {
		_, _, _, err := w.Complete(t.Context(), "a", id, named, -1, false)
		require.ErrorIs(t, err, want)
	}
	_, _, _, err := w.Complete(t.Context(), "a", id, nil, -1, false)
	require.ErrorIs(t, err, ErrPart)
	_, _, _, err = w.Complete(t.Context(), "b", id, []Part{last}, -1, false)
	require.ErrorIs(t, err, ErrNoUpload, "it is for another key")
	for _, n := range []int{0, MostParts + 1} {
		_, err := w.PutPart(t.Context(), "a", id, n, strings.NewReader(""), 0)
		require.ErrorIs(t, err, ErrPart)
	}
	_, err = w.PutPart(t.Context(), "a", "../../x", 1, strings.NewReader(""), 0)
	require.ErrorIs(t, err, ErrNoUpload)

	_, _, _, err = w.Complete(t.Context(), "a", id, []Part{last}, 2, false)
	require.ErrorIs(t, err, ErrPartSum)

	// If absent, and there is one: the upload stays open.
	w.puts(t, "a", "there")
	_, _, put, err := w.Complete(t.Context(), "a", id, []Part{last}, -1, true)
	require.NoError(t, err)
	require.False(t, put)
	require.Equal(t, "there", w.gets(t, "a", 0, -1))

	require.NoError(t, w.Abort(t.Context(), "a", id))
	require.Empty(t, w.below(s, openDir))
	require.Empty(t, w.below(s, partsDir))
	require.ErrorIs(t, w.Abort(t.Context(), "a", id), ErrNoUpload)
	_, err = w.Begin(t.Context(), "a", Head{Meta: map[string]string{"x": strings.Repeat("x", 4040)}})
	require.ErrorIs(t, err, ErrHead)
}

// A part that arrives while the upload ends leaves nothing, and has no ETag to be named by.
func TestArea_APartAfterTheEnd(t *testing.T) {
	w, s := area(t)
	id := w.begin(t, "a")
	from := readers{strings.NewReader("x"), func() { require.NoError(t, w.Abort(t.Context(), "a", id)) }}
	_, err := w.PutPart(t.Context(), "a", id, 1, &from, 1)
	require.ErrorIs(t, err, ErrNoUpload)
	require.Empty(t, w.below(s, "s3"))
}

// readers does something once its bytes were read.
type readers struct {
	io.Reader
	then func()
}

func (r *readers) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF && r.then != nil {
		r.then()
		r.then = nil
	}
	return n, err
}

// Of many uploads that complete for one key if it is absent, one wins; of many that complete the same one, all get the same object.
func TestArea_ManyComplete(t *testing.T) {
	w, _ := area(t)
	var won atomic.Int64
	var all sync.WaitGroup
	for range 30 {
		id := w.begin(t, "lock")
		p := w.part(t, "lock", id, 1, []byte(id))
		all.Go(func() {
			if _, _, put, err := w.Complete(t.Context(), "lock", id, []Part{p}, -1, true); err == nil && put {
				won.Add(1)
			}
		})
	}
	all.Wait()
	require.EqualValues(t, 1, won.Load())
	require.NotEmpty(t, w.gets(t, "lock", 0, -1))
}
