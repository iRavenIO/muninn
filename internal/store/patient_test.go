package store

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// deadlines is a connection that notes what is asked of it, in order.
type deadlines struct {
	*httptest.ResponseRecorder
	did []any
}

func (d *deadlines) SetWriteDeadline(t time.Time) error { d.did = append(d.did, t); return nil }

func (d *deadlines) Write(p []byte) (int, error) {
	d.did = append(d.did, len(p))
	return d.ResponseRecorder.Write(p)
}

// The deadline is moved on before every write, so that only the time between two counts.
func TestPatient_MovesTheDeadlineBeforeEachWrite(t *testing.T) {
	d := &deadlines{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	p := (&Handlers{}).patient(d)
	for _, n := range []int{1, 2} {
		_, err := p.Write(make([]byte, n))
		require.NoError(t, err)
	}
	require.Len(t, d.did, 4)
	for i, n := range []int{1, 2} {
		at, ok := d.did[2*i].(time.Time)
		require.True(t, ok)
		require.WithinRange(t, at, before.Add(stallAfter), time.Now().Add(stallAfter))
		require.Equal(t, n, d.did[2*i+1])
	}
	require.Equal(t, 2*time.Minute, stallAfter)
}

// A caller who takes nothing is broken off: the slot and the stream of the store are given back.
func TestSlowCaller_IsBrokenOff(t *testing.T) {
	for _, path := range []string{byID(""), exportOf} {
		w := newWorld(t)
		w.limits.FileBytes = 64 << 20
		id := w.file("a", 0, random(32<<20))
		under := w.h.exports.total
		if path != exportOf {
			path, under = byID(id), w.h.downloads.total
		}
		w.h.Stall = 200 * time.Millisecond
		res := w.open(path)
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.Equal(t, 1, under())
		require.Eventually(t, func() bool { return under() == 0 }, 30*time.Second, time.Millisecond, path)
		_, err := io.ReadAll(res.Body)
		require.Error(t, err, "%s: broken off, not ended as if it were whole", path)
		require.NoError(t, res.Body.Close())
	}
}

func TestDownload_BoundPerCaller(t *testing.T) {
	w := newWorld(t)
	w.limits.FileBytes = 64 << 20
	id := w.file("a", 0, random(16<<20))
	var open []io.Closer
	for range maxDownloads {
		res := w.open(byID(id))
		require.Equal(t, http.StatusOK, res.StatusCode)
		open = append(open, res.Body)
	}
	got := w.get(byID(id), "Range", "bytes=0-1")
	require.Equal(t, 429, got.status)
	require.Equal(t, "rate_limited", got.code(t))
	require.NotEmpty(t, got.header.Get("Retry-After"))
	require.Equal(t, 200, w.do(w.token, "HEAD", byID(id), nil).status, "what sends no bytes is not counted")
	for _, c := range open {
		require.NoError(t, c.Close())
	}
	require.Eventually(t, func() bool { return w.h.downloads.total() == 0 }, 30*time.Second, time.Millisecond)
}

func TestGet_NoWriteLimit(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, random(3<<20))
	w.limitWrites(time.Nanosecond)
	require.Len(t, w.get(byID(id)).body, 3<<20)
}
