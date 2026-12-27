package store

import (
	"io"
	"math"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/logx"
)

// safe are the types that a file is served as. No type that a browser runs or shows as a page of this origin is one
// of them, whatever the writer claimed.
var safe = map[string]string{
	"text/plain": "text/plain; charset=utf-8", "text/markdown": "text/markdown; charset=utf-8",
	"text/csv": "text/csv; charset=utf-8", "application/json": "application/json", "application/pdf": "application/pdf",
	"image/png": "image/png", "image/jpeg": "image/jpeg", "image/gif": "image/gif", "image/webp": "image/webp",
}

func served(media, kind string) string {
	if media == "" {
		media = map[string]string{domain.KindNote: "text/markdown", domain.KindText: "text/plain"}[kind]
	}
	if t, ok := safe[media]; ok {
		return t
	}
	return "application/octet-stream"
}

// span reads the header Range for a file of size bytes. One range gives its part; a range that begins past the end
// cannot be answered; several ranges, and what is no range, give the whole file.
func span(header string, size int64) (from, to int64, part, past bool) {
	spec, ok := strings.CutPrefix(header, "bytes=")
	first, last, dash := strings.Cut(spec, "-")
	if !ok || !dash || strings.Contains(spec, ",") {
		return 0, size, false, false
	}
	if first == "" {
		n, ok := number(last)
		if !ok {
			return 0, size, false, false
		}
		return max(size-n, 0), size, true, n == 0 || size == 0
	}
	from, ok = number(first)
	if !ok {
		return 0, size, false, false
	}
	to = size
	if last != "" {
		end, ok := number(last)
		if !ok || end < from {
			return 0, size, false, false
		}
		to = min(end, math.MaxInt64-1) + 1
	}
	return from, min(to, size), true, from >= size
}

func (h *Handlers) getFile(w http.ResponseWriter, r *http.Request) error {
	version := 0
	if q := r.URL.Query(); q.Has("version") {
		n, ok := number(q.Get("version"))
		if !ok || n < 1 || n > math.MaxInt32 {
			return httpx.Invalid("version")
		}
		version = int(n)
	}
	rd, f, err := h.opened(r)
	if err != nil {
		return err
	}
	if version == 0 {
		version = f.Newest()
	}
	i := slices.IndexFunc(f.Versions, func(v domain.Version) bool { return v.N == version && !v.Removed })
	if i < 0 {
		return noFile()
	}
	v := f.Versions[i]
	etag := `"` + v.SHA256 + `"`
	status, from, to := http.StatusOK, int64(0), v.Size
	if want := r.Header.Get("Range"); want != "" && r.Method == http.MethodGet &&
		(r.Header.Get("If-Range") == "" || r.Header.Get("If-Range") == etag) {
		a, b, part, past := span(want, v.Size)
		if past {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(v.Size, 10))
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return nil
		}
		if part {
			status, from, to = http.StatusPartialContent, a, b
		}
	}
	head := func() {
		set := w.Header().Set
		set("Content-Type", served(f.MediaType, f.Kind))
		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(f.Path)})
		if disposition == "" {
			disposition = "attachment"
		}
		set("Content-Disposition", disposition)
		set("X-Content-Type-Options", "nosniff")
		set("Content-Security-Policy", "default-src 'none'; sandbox")
		set("Cache-Control", "private, no-store")
		set("Accept-Ranges", "bytes")
		set("odin-version", strconv.Itoa(v.N))
		set("odin-file-id", f.ID)
		set("ETag", etag)
		set("Content-Length", strconv.FormatInt(to-from, 10))
		if status == http.StatusPartialContent {
			set("Content-Range", "bytes "+strconv.FormatInt(from, 10)+"-"+strconv.FormatInt(to-1, 10)+"/"+
				strconv.FormatInt(v.Size, 10))
		}
	}
	if r.Method == http.MethodHead {
		head()
		w.WriteHeader(status)
		return nil
	}
	release, err := h.downloads.take(r.Context(), maxDownloads)
	if err != nil {
		return err
	}
	defer release()
	var body io.ReadCloser
	if status == http.StatusPartialContent {
		body, err = rd.OpenRange(r.Context(), f.ID, v.N, from, to)
	} else {
		body, _, err = rd.Open(r.Context(), f.ID, v.N)
	}
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	return send(h.patient(w), r, status, head, body, to-from)
}

// send gives n bytes of body without holding more than two buffers of them. The last buffer read is held back until
// the body has ended as it should, so that an answer with a fault never ends as if it were whole: before the first
// byte it is an error, after it the connection is broken off.
func send(w http.ResponseWriter, r *http.Request, status int, head func(), body io.Reader, n int64) error {
	held, next := make([]byte, 64<<10), make([]byte, 64<<10)
	read := func(into []byte) (int, error) {
		got := 0
		for got < len(into) {
			m, err := body.Read(into[got:])
			got += m
			if err != nil {
				return got, err
			}
		}
		return got, nil
	}
	begun := false
	fail := func(err error) error {
		if !begun {
			return err
		}
		logx.Event(r.Context(), "muninn.download.cut")
		panic(http.ErrAbortHandler)
	}
	write := func(p []byte) bool {
		if !begun {
			head()
			w.WriteHeader(status)
			begun = true
		}
		_, err := w.Write(p)
		return err == nil // or the caller is gone
	}
	size, err := read(held)
	total := int64(size)
	for err == nil {
		var m int
		m, err = read(next)
		if err != nil && err != io.EOF {
			return fail(err)
		}
		if total += int64(m); total > n {
			return fail(errs.New("internal_error"))
		}
		if !write(held[:size]) {
			return nil
		}
		held, next, size = next, held, m
	}
	if err != io.EOF {
		return fail(err)
	}
	if total != n {
		return fail(errs.New("internal_error"))
	}
	write(held[:size])
	return nil
}
