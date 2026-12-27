package store

import (
	"bufio"
	"bytes"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func parseDisposition(v string) (string, map[string]string, error) { return mime.ParseMediaType(v) }

// big is a body of several pieces whose every byte says where it is.
func big(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i>>13)
	}
	return string(b)
}

func TestGet_Range(t *testing.T) {
	w := newWorld(t)
	body := big(2<<20 + 17) // three pieces of the object
	id := w.file("big", 0, body)
	n := len(body)
	for _, c := range []struct {
		ask      string
		from, to int // to is past the last byte
	}{
		{"bytes=0-0", 0, 1}, {"bytes=0-99", 0, 100}, {"bytes=1048575-1048577", 1<<20 - 1, 1<<20 + 2},
		{"bytes=2097152-", 2 << 20, n}, {"bytes=-10", n - 10, n}, {"bytes=-999999999", 0, n},
		{"bytes=5-999999999", 5, n}, {"bytes=" + strconv.Itoa(n-1) + "-", n - 1, n},
	} {
		got := w.get(byID(id), "Range", c.ask)
		require.Equal(t, 206, got.status, "%s %s", c.ask, got.body)
		require.Equal(t, body[c.from:c.to], string(got.body), c.ask)
		require.Equal(t, "bytes "+strconv.Itoa(c.from)+"-"+strconv.Itoa(c.to-1)+"/"+strconv.Itoa(n),
			got.header.Get("Content-Range"), c.ask)
		require.Equal(t, strconv.Itoa(c.to-c.from), got.header.Get("Content-Length"))
		require.Equal(t, "attachment; filename=big", got.header.Get("Content-Disposition"))
		require.Equal(t, "nosniff", got.header.Get("X-Content-Type-Options"))
	}
	for _, past := range []string{"bytes=" + strconv.Itoa(n) + "-", "bytes=999999999-", "bytes=-0"} {
		got := w.get(byID(id), "Range", past)
		require.Equal(t, 416, got.status, past)
		require.Equal(t, "bytes */"+strconv.Itoa(n), got.header.Get("Content-Range"))
		require.Empty(t, got.body)
	}
	// Several ranges, and what is no range, give the whole file.
	for _, whole := range []string{"bytes=0-1,3-4", "bytes=5-4", "bytes=a-b", "lines=1-2", "bytes=", "bytes=-"} {
		got := w.get(byID(id), "Range", whole)
		require.Equal(t, 200, got.status, whole)
		require.Len(t, got.body, n, whole)
	}
	etag := w.do(w.token, "HEAD", byID(id), nil).header.Get("ETag")
	require.Equal(t, 206, w.get(byID(id), "Range", "bytes=0-1", "If-Range", etag).status)
	require.Equal(t, 200, w.get(byID(id), "Range", "bytes=0-1", "If-Range", `"other"`).status)
	empty := w.file("empty", 0, "")
	for _, ask := range []string{"bytes=0-", "bytes=0-0", "bytes=-1"} {
		got := w.get(byID(empty), "Range", ask)
		require.Equal(t, 416, got.status, ask)
		require.Equal(t, "bytes */0", got.header.Get("Content-Range"))
	}
}

// raw reads an answer as far as it comes.
func (w *world) raw(address string, headers ...string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(w.t.Context(), "GET", w.base+address, nil)
	require.NoError(w.t, err)
	req.Header.Set("Authorization", "Bearer "+w.token)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return res, b, err
}

// A download that meets a corrupt piece never ends as if it were whole.
func TestGet_Corrupt(t *testing.T) {
	const header, piece = 20, 1<<20 + 16 // as the object stands in the store
	body := big(5 << 20)
	for name, c := range map[string]struct {
		damage func(o []byte) []byte
		range_ string
		begun  bool
	}{
		"the first piece":    {func(o []byte) []byte { o[100] ^= 1; return o }, "", false},
		"a later piece":      {func(o []byte) []byte { o[header+3*piece+5] ^= 1; return o }, "", true},
		"the last byte":      {func(o []byte) []byte { o[len(o)-1] ^= 1; return o }, "", true},
		"cut at a piece":     {func(o []byte) []byte { return o[:header+3*piece] }, "", true},
		"one piece more":     {func(o []byte) []byte { return append(o, o[header:header+piece]...) }, "", true},
		"a range into it":    {func(o []byte) []byte { o[header+3*piece+5] ^= 1; return o }, "bytes=0-", true},
		"a range of a short": {func(o []byte) []byte { return o[:header+3*piece] }, "bytes=0-9", false},
		"gone":               {func([]byte) []byte { return nil }, "", false},
	} {
		w := newWorld(t)
		id := w.file("big", 0, body)
		key := w.mem.under("/v/")[0]
		if damaged := c.damage(bytes.Clone(w.mem.objects[key])); damaged == nil {
			delete(w.mem.objects, key)
		} else {
			w.mem.objects[key] = damaged
		}
		var headers []string
		if c.range_ != "" {
			headers = []string{"Range", c.range_}
		}
		res, got, err := w.raw(byID(id), headers...)
		if c.begun {
			// Either the answer broke before its head, or its body did.
			require.Error(t, err, "%s: %d bytes came as a whole answer: %.200s", name, len(got), got)
			require.Less(t, len(got), len(body), name)
			require.True(t, strings.HasPrefix(body, string(got)), "%s: only checked bytes came", name)
		} else {
			require.NoError(t, err, name)
			require.Equal(t, 500, res.StatusCode, "%s %s", name, got)
			require.Contains(t, string(got), "internal_error")
			require.Empty(t, res.Header.Get("Content-Disposition"))
		}
	}
}

type counted struct {
	r io.Reader
	n *atomic.Int64
}

func (c counted) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// No route holds a whole file: the store is given the first bytes of an upload long before the last were sent, and a
// download is answered before the object was read to its end.
func TestStreams(t *testing.T) {
	w := newWorld(t)
	w.limits.FileBytes = 64 << 20
	body := big(32 << 20)
	sent := &atomic.Int64{}
	var first int64 = -1
	w.mem.onPut = func(key string, r io.Reader) io.Reader {
		if !strings.Contains(key, "/v/") {
			return r
		}
		head := make([]byte, 100)
		_, err := io.ReadFull(r, head)
		require.NoError(t, err)
		first = sent.Load()
		return io.MultiReader(bytes.NewReader(head), r)
	}
	req, err := http.NewRequestWithContext(t.Context(), "PUT", w.base+at("big"), counted{strings.NewReader(body), sent})
	require.NoError(t, err)
	req.ContentLength = int64(len(body))
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("odin-base", "0")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, 201, res.StatusCode)
	require.Less(t, first, int64(len(body)/2), "the body was held before it was stored")

	read := &atomic.Int64{}
	w.mem.onGet = func(key string, r io.Reader) io.Reader {
		if !strings.Contains(key, "/v/") {
			return r
		}
		return counted{r, read}
	}
	req, err = http.NewRequestWithContext(t.Context(), "GET", w.base+at("big"), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+w.token)
	res, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Less(t, read.Load(), int64(len(body)/2), "the object was held before it was answered")
	got, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(got))
}

// A body that ends before its declared length leaves nothing. A longer one is not possible: the length frames it.
func TestPut_BrokenOff(t *testing.T) {
	w := newWorld(t)
	conn, err := net.Dial("tcp", strings.TrimPrefix(w.base, "http://"))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, "PUT "+at("a")+" HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+w.token+
		"\r\nodin-base: 0\r\nContent-Length: 2000000\r\n\r\n"+big(1<<20+5))
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	got, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, 400, res.StatusCode, "%s", got)
	require.Contains(t, string(got), "invalid_request")
	require.Empty(t, w.versions())
	require.Equal(t, 0.0, w.get(root + "/me").json(t)["head"])
}
