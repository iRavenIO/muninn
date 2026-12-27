package store

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/stretchr/testify/require"
)

const exportOf = root + "/me/export"

type packed struct {
	body string
	at   time.Time
}

// unpack reads an archive to its very end; an error says that it is not whole.
func unpack(b []byte) (map[string]packed, error) {
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	r := tar.NewReader(z)
	out := map[string]packed{}
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			// The end of the compressed stream, with its checksum, has to be there too.
			_, err = io.Copy(io.Discard, z)
			return out, err
		}
		if err != nil {
			return out, err
		}
		if h.Typeflag != tar.TypeReg || h.Format != tar.FormatPAX && h.Format != tar.FormatUSTAR {
			return out, errors.New("not a file of a PAX archive: " + h.Name)
		}
		body, err := io.ReadAll(r)
		if err != nil {
			return out, err
		}
		if _, twice := out[h.Name]; twice {
			return out, errors.New("twice: " + h.Name)
		}
		out[h.Name] = packed{string(body), h.ModTime.UTC()}
	}
}

func TestExport_TarHoldsNewestVersions_NoTrash_NoMuninnFolder(t *testing.T) {
	w := newWorld(t)
	start := w.clock.Now()
	long := strings.Repeat("ß", 100) + "/" + strings.Repeat("日本語", 28) + "/" + strings.Repeat("x", 200) + ".txt"
	w.file("a/old.md", 0, "first")
	w.clock.Add(time.Hour + 1500*time.Millisecond)
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user}) // the first one has ended
	w.file("a/old.md", 1, "second")
	w.file(long, 0, "long")
	w.file("empty", 0, "")
	gone := w.file("gone", 0, "trash")
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(gone), nil, "odin-base", "1").status)
	_, _, err := w.space().Commit(t.Context(), "muninn",
		[]space.Change{{Op: domain.OpPut, Path: ".muninn/own", Body: strings.NewReader("mine")}})
	require.NoError(t, err)
	got := w.get(exportOf)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, "application/gzip", got.header.Get("Content-Type"))
	require.Equal(t, `attachment; filename=muninn-export.tar.gz`, got.header.Get("Content-Disposition"))
	require.Equal(t, "nosniff", got.header.Get("X-Content-Type-Options"))
	require.Equal(t, "private, no-store", got.header.Get("Cache-Control"))
	require.Equal(t, "7", got.header.Get("odin-head"))
	files, err := unpack(got.body)
	require.NoError(t, err)
	later := start.Add(time.Hour + 1500*time.Millisecond)
	require.Equal(t, map[string]packed{"a/old.md": {"second", later}, long: {"long", later}, "empty": {"", later}}, files)
	require.Empty(t, w.mem.under("/access/"))

	head := w.do(w.token, "HEAD", exportOf, nil)
	require.Equal(t, 200, head.status)
	require.Empty(t, head.body)

	empty := newWorld(t)
	files, err = unpack(empty.get(exportOf).body)
	require.NoError(t, err)
	require.Empty(t, files)
}

// A path of the space cannot leave the folder that the archive is unpacked in, on any system.
func TestExport_NamesStayInside(t *testing.T) {
	w := newWorld(t)
	// A file may have the name of a folder in a space, not on a disk.
	for _, p := range []string{`..\..\up`, `\root`, "C:", "c:x/y", "a/C:", "%5Croot", "a"} {
		require.Equal(t, 201, w.put(p, 0, p).status, p)
	}
	files, err := unpack(w.get(exportOf).body)
	require.NoError(t, err)
	require.Len(t, files, 7, "none hides another")
	bodies := map[string]string{}
	for name, f := range files {
		require.NotContains(t, name, `\`, name)
		require.False(t, len(name) > 1 && name[1] == ':', name)
		require.False(t, strings.HasPrefix(name, "/"), name)
		require.NotContains(t, strings.Split(name, "/"), "..")
		bodies[f.body] = name
	}
	require.Len(t, bodies, 7)
	require.True(t, strings.HasPrefix(bodies["a"], "a~fil_"), bodies["a"])
	require.Equal(t, "a/C:", bodies["a/C:"])
}

// broke asks for the export and says that it did not end as if it were whole.
func broke(t *testing.T, w *world, token string) {
	t.Helper()
	path := exportOf
	if token != w.token {
		path = root + "/" + w.user + "/export"
	}
	p := w.start(token, path)
	select {
	case a, ok := <-p.done:
		if ok {
			require.Equal(t, 500, a.status, "an archive with a fault ended as whole (%d bytes) %.300s", len(a.body), a.body)
		}
	case <-time.After(30 * time.Second):
		require.FailNow(t, "no end")
	}
}

// random is a body that does not compress, so that what is sent says how far the archive got.
func random(n int) string {
	b := make([]byte, n)
	x := uint32(2463534242)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return string(b)
}

// keyOf gives the object of the newest version of the file at a path.
func keyOf(t *testing.T, w *world, path string) string {
	t.Helper()
	st, err := w.space().State(t.Context())
	require.NoError(t, err)
	f := st.Files[st.ByPath[path]]
	keys := w.mem.under("/" + f.Versions[len(f.Versions)-1].Object)
	require.Len(t, keys, 1)
	return keys[0]
}

type lost struct {
	r    io.Reader
	left int
}

func (l *lost) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, errors.New("the store is gone")
	}
	n, err := l.r.Read(p[:min(len(p), l.left)])
	l.left -= n
	return n, err
}

func TestExport_FaultBreaksIt(t *testing.T) {
	for name, damage := range map[string]func(w *world, key string){
		"a corrupt piece": func(w *world, key string) {
			o := bytes.Clone(w.mem.objects[key])
			o[len(o)-100] ^= 1
			w.mem.objects[key] = o
		},
		"cut at a piece": func(w *world, key string) { w.mem.objects[key] = w.mem.objects[key][:20+1<<20+16] },
		"a lost object":  func(w *world, key string) { delete(w.mem.objects, key) },
		"a lost store": func(w *world, key string) {
			w.mem.onGet = func(k string, r io.Reader) io.Reader {
				if k == key {
					return &lost{r, 1<<20 + 500}
				}
				return r
			}
		},
	} {
		for _, place := range []string{"a", "b"} { // the first file, and one after bytes have gone out
			w := newWorld(t)
			w.file("a", 0, random(2<<20+5))
			w.file("b", 0, random(2<<20+7))
			damage(w, keyOf(t, w, place))
			p := w.start(w.token, exportOf)
			select {
			case a, ok := <-p.done:
				if !ok {
					continue // broken off
				}
				require.Equal(t, 500, a.status, "%s in %s: ended as if it were whole", name, place)
			case <-time.After(30 * time.Second):
				require.FailNow(t, "no end")
			}
		}
	}
}

// The state is taken once: a file that is purged while the export runs is not left out in silence.
func TestExport_PurgedMeanwhile(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, random(2<<20))
	w.file("b", 0, "x")
	second, first := keyOf(t, w, "b"), keyOf(t, w, "a")
	w.mem.onGet = func(k string, r io.Reader) io.Reader {
		if k == first {
			delete(w.mem.objects, second) // the hook runs under the store's lock
		}
		return r
	}
	broke(t, w, w.token)
}

// What is written while the export runs is not in it.
func TestExport_StateTakenOnce(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, "old")
	w.file("b", 0, "old")
	first := keyOf(t, w, "a")
	sp := w.space()
	st, err := sp.State(t.Context())
	require.NoError(t, err)
	b := st.Files[st.ByPath["b"]]
	done := make(chan error, 1)
	w.mem.onGet = func(k string, r io.Reader) io.Reader {
		if k == first {
			w.mem.onGet = nil
			go func() {
				_, _, err := sp.Commit(t.Context(), "user", []space.Change{
					{Op: domain.OpPut, FileID: b.ID, Path: "b", Base: 1, Body: strings.NewReader("new")},
					{Op: domain.OpPut, Path: "c", Body: strings.NewReader("new")}})
				done <- err
			}()
			return &after{r: r, wait: done, t: t}
		}
		return r
	}
	files, err := unpack(w.get(exportOf).body)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, slices.Sorted(maps.Keys(files)))
	require.Equal(t, "old", files["b"].body)
}

// after reads nothing before a write has ended.
type after struct {
	r    io.Reader
	wait chan error
	t    *testing.T
}

func (a *after) Read(p []byte) (int, error) {
	if a.wait != nil {
		require.NoError(a.t, <-a.wait)
		a.wait = nil
	}
	return a.r.Read(p)
}

// The archive is sent as it is made: the first bytes are there before the last file is read.
func TestExport_Streams(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, random(3<<20))
	w.file("b", 0, "x")
	last := keyOf(t, w, "b")
	read := make(chan struct{})
	w.mem.onGet = func(k string, r io.Reader) io.Reader {
		if k == last {
			return &after{r: r, wait: released(read), t: t}
		}
		return r
	}
	res := w.open(exportOf)
	defer func() { _ = res.Body.Close() }()
	head := make([]byte, 1<<20)
	_, err := io.ReadFull(res.Body, head)
	require.NoError(t, err)
	close(read)
	rest, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	files, err := unpack(append(head, rest...))
	require.NoError(t, err)
	require.Len(t, files, 2)
}

func released(c chan struct{}) chan error {
	out := make(chan error, 1)
	go func() {
		<-c
		out <- nil
	}()
	return out
}

func TestExport_BoundPerCaller(t *testing.T) {
	w := newWorld(t)
	w.limits.FileBytes = 64 << 20
	w.file("a", 0, random(32<<20)) // more than the buffers of a connection hold
	var open []io.Closer
	for range maxExports {
		res := w.open(exportOf) // and reads nothing
		require.Equal(t, 200, res.StatusCode)
		open = append(open, res.Body)
	}
	got := w.get(exportOf)
	require.Equal(t, 429, got.status, "%d", len(got.body))
	require.Equal(t, "rate_limited", got.code(t))
	require.NotEmpty(t, got.header.Get("Retry-After"))
	for _, c := range open {
		require.NoError(t, c.Close())
	}
	require.Eventually(t, func() bool { return w.h.exports.total() == 0 }, 30*time.Second, time.Millisecond)
}

func TestExport_Member(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, "one")
	w.file("b", 0, "two")
	_, owner := w.member("owner")
	_, reader := w.member("reader")
	path := root + "/" + w.user + "/export"
	require.Equal(t, "forbidden", w.do(reader, "GET", path, nil).code(t))
	got := w.do(owner, "GET", path, nil)
	require.Equal(t, 200, got.status, "%s", got.body)
	files, err := unpack(got.body)
	require.NoError(t, err)
	require.Len(t, files, 2)
	records := w.get(root + "/me/access").json(t)["records"].([]any)
	require.Len(t, records, 1, "once, not once for each file")
	require.Nil(t, records[0].(map[string]any)["file"])

	// A consent that ends while the archive is sent ends it.
	w.mode = "consent"
	w.consents.live.Store(true)
	w.clock.Add(time.Second)
	second := keyOf(t, w, "b")
	w.mem.onGet = func(k string, r io.Reader) io.Reader {
		if k == second {
			w.consents.live.Store(false)
			w.clock.Add(time.Second)
		}
		return r
	}
	broke(t, w, owner)
}

func TestExport_NoWriteLimit(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, random(3<<20))
	w.limitWrites(time.Nanosecond)
	files, err := unpack(w.get(exportOf).body)
	require.NoError(t, err)
	require.Len(t, files, 1)
}
