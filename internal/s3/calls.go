package s3

import (
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/logx"

	"github.com/iRavenIO/muninn/internal/s3/sign"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who"
)

const (
	mostPut    = 5 << 30 // bytes of an object that comes in one call, as with S3 itself
	mostSent   = 6 << 30 // the same with the frame of its pieces
	mostMeta   = 2 << 10
	mostKeys   = 1000
	stallAfter = 2 * time.Minute
	metaPrefix = "X-Amz-Meta-"
)

// kept are the headers that an object keeps.
var kept = []string{"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language", "Content-Type", "Expires"}

// asks refuses a call whose query or headers ask for what the door does not do: to leave it out without a word would be a wrong answer.
func asks(r *http.Request, query ...string) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "InvalidArgument", "The query cannot be read.")
	}
	for name, v := range q {
		if name != "x-id" && !slices.Contains(query, name) {
			return nil, notSupported("The parameter " + name + " is not supported.")
		}
		if len(v) > 1 {
			return nil, refuse(http.StatusBadRequest, "InvalidArgument", "The parameter "+name+" is there twice.")
		}
	}
	for name := range r.Header {
		for _, no := range []string{"X-Amz-Copy-Source", "X-Amz-Grant-", "X-Amz-Object-Lock-", "X-Amz-Server-Side-Encryption-Customer-",
			"X-Amz-Tagging", "X-Amz-Website-", "X-Amz-Write-Offset-"} {
			if strings.HasPrefix(name, no) {
				return nil, notSupported("The header " + strings.ToLower(name) + " is not supported.")
			}
		}
	}
	if acl := r.Header.Get("X-Amz-Acl"); acl != "" && acl != "private" && acl != "bucket-owner-full-control" {
		return nil, notSupported("An object is open to nobody but those who may read the space.")
	}
	return q, nil
}

// reader opens the area of the space in the address. What a member reads stands in the record first.
func (h *Handlers) reader(r *http.Request) (*space.Area, error) {
	a, err := h.Gate.Resolve(r.Context(), credential.From(r.Context()), r.PathValue("space"), true)
	if err != nil {
		return nil, err
	}
	rd, err := a.Read(r.Context(), who.Opening{Route: r.Pattern})
	if err != nil {
		return nil, err
	}
	return rd.Area()
}

func (h *Handlers) writer(r *http.Request) (*space.AreaWriter, error) {
	a, err := h.Gate.Resolve(r.Context(), credential.From(r.Context()), r.PathValue("space"), true)
	if err != nil {
		return nil, err
	}
	w, err := a.Write()
	if err != nil {
		return nil, err
	}
	return w.Area(), nil
}

func (h *Handlers) stall() time.Duration {
	if h.Stall == 0 {
		return stallAfter
	}
	return h.Stall
}

// patient moves the deadline of the connection on with each piece, in both directions.
type patient struct {
	c     *http.ResponseController
	from  io.Reader
	to    io.Writer
	stall time.Duration
}

func (p patient) Read(b []byte) (int, error) {
	_ = p.c.SetReadDeadline(time.Now().Add(p.stall)) // the clock of the connection
	n, err := p.from.Read(b)
	if err == io.EOF {
		// The store may still take its time. After a fault the deadline stays, or the server would wait for the rest of the body.
		_ = p.c.SetReadDeadline(time.Time{})
	}
	return n, err
}

func (p patient) Write(b []byte) (int, error) {
	_ = p.c.SetWriteDeadline(time.Now().Add(p.stall))
	return p.to.Write(b)
}

func (h *Handlers) put(w http.ResponseWriter, r *http.Request, s *sign.Signed) error {
	key := r.PathValue("key")
	if key == "" {
		return h.whole(w, r, s)
	}
	if r.URL.Query().Has("uploadId") {
		return h.putPart(w, r, s)
	}
	if _, err := asks(r); err != nil {
		return err
	}
	absent, err := ifAbsent(r)
	if err != nil {
		return err
	}
	head, err := headOf(r.Header)
	if err != nil {
		return err
	}
	body, err := s.Body(r)
	if err != nil {
		return err
	}
	if body.Size > mostPut {
		return refuse(http.StatusBadRequest, "EntityTooLarge", "An object that comes in one call has at most 5 GiB.")
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	from := patient{c: http.NewResponseController(w), from: body, stall: h.stall()}
	tag, put, err := area.Put(r.Context(), key, head, from, body.Size, absent)
	if err != nil {
		return err
	}
	if !put {
		return refuse(http.StatusPreconditionFailed, "PreconditionFailed", "There is an object with this key.")
	}
	for name, sum := range body.Sums() {
		w.Header().Set(name, sum)
	}
	w.Header().Set("ETag", `"`+tag+`"`)
	w.WriteHeader(http.StatusOK)
	return nil
}

// ifAbsent reads the condition of a put.
func ifAbsent(r *http.Request) (bool, error) {
	none := r.Header.Values("If-None-Match")
	if r.Header.Get("If-Match") != "" || len(none) > 1 || len(none) == 1 && none[0] != "*" {
		return false, notSupported("The only condition of a put is If-None-Match: *.")
	}
	return len(none) == 1, nil
}

func headOf(from http.Header) (space.Head, error) {
	h := space.Head{Headers: map[string]string{}, Meta: map[string]string{}}
	for _, name := range kept {
		v := from.Get(name)
		if name == "Content-Encoding" {
			v = sign.Encoding(v)
		}
		if v != "" {
			h.Headers[name] = v
		}
	}
	size := 0
	for name, v := range from {
		if short, ok := strings.CutPrefix(name, metaPrefix); ok {
			h.Meta[strings.ToLower(short)] = strings.Join(v, ",")
			size += len(short) + len(h.Meta[strings.ToLower(short)])
		}
	}
	if size > mostMeta {
		return h, space.ErrHead
	}
	for _, m := range []map[string]string{h.Headers, h.Meta} {
		for name, v := range m {
			if !utf8.ValidString(name) || !utf8.ValidString(v) {
				return h, refuse(http.StatusBadRequest, "InvalidArgument", "A header of the object is not UTF-8 text.")
			}
		}
	}
	return h, nil
}

func (h *Handlers) remove(w http.ResponseWriter, r *http.Request, s *sign.Signed) error {
	key := r.PathValue("key")
	if key == "" {
		return h.whole(w, r, s)
	}
	if r.URL.Query().Has("uploadId") {
		return h.abort(w, r)
	}
	if _, err := asks(r); err != nil {
		return err
	}
	if r.Header.Get("If-Match") != "" {
		return notSupported("A condition of a delete is not supported.")
	}
	area, err := h.writer(r)
	if err != nil {
		return err
	}
	if err := area.Delete(r.Context(), key); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handlers) get(w http.ResponseWriter, r *http.Request, s *sign.Signed) error {
	key := r.PathValue("key")
	if key == "" {
		return h.bucket(w, r, s)
	}
	if r.Method == http.MethodGet && r.URL.Query().Has("uploadId") {
		return h.parts(w, r)
	}
	if _, err := asks(r); err != nil {
		return err
	}
	area, err := h.reader(r)
	if err != nil {
		return err
	}
	o, err := area.Open(r.Context(), key)
	if err != nil {
		return err
	}
	defer func() { _ = o.Close() }()
	tag := `"` + o.ETag + `"`
	if want := r.Header.Get("If-Match"); want != "" && !names(want, tag) {
		return refuse(http.StatusPreconditionFailed, "PreconditionFailed", "The object has another ETag.")
	}
	w.Header().Set("ETag", tag)
	w.Header().Set("Last-Modified", o.Modified.UTC().Format(http.TimeFormat))
	if had := r.Header.Get("If-None-Match"); had != "" && names(had, tag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	status, from, to := http.StatusOK, int64(0), o.Size
	if want := r.Header.Get("Range"); want != "" && (r.Header.Get("If-Range") == "" || r.Header.Get("If-Range") == tag) {
		a, b, part, past := span(want, o.Size)
		if past {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(o.Size, 10))
			return refuse(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The object ends before the range.")
		}
		if part {
			status, from, to = http.StatusPartialContent, a, b
		}
	}
	body, err := o.Range(from, to)
	if err != nil {
		return err
	}
	set := w.Header().Set
	set("Content-Type", "binary/octet-stream")
	for _, name := range kept {
		if v := o.Head.Headers[name]; v != "" {
			set(name, v)
		}
	}
	for name, v := range o.Head.Meta {
		// As it is, in lower case: boto3 gives the names to its caller in the case that they have in the answer.
		w.Header()[strings.ToLower(metaPrefix)+name] = []string{v}
	}
	// The address is one of the installation's own: a page that a user stored must not run there.
	set("Content-Security-Policy", "default-src 'none'; sandbox")
	set("X-Content-Type-Options", "nosniff")
	set("Accept-Ranges", "bytes")
	set("Content-Length", strconv.FormatInt(to-from, 10))
	if status == http.StatusPartialContent {
		set("Content-Range", "bytes "+strconv.FormatInt(from, 10)+"-"+strconv.FormatInt(to-1, 10)+"/"+strconv.FormatInt(o.Size, 10))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return nil
	}
	if _, err := io.CopyBuffer(patient{c: http.NewResponseController(w), to: w, stall: h.stall()}, struct{ io.Reader }{body},
		make([]byte, 64<<10)); err != nil {
		// The length was told, so the caller sees that the bytes are not whole.
		logx.Event(r.Context(), "muninn.download.cut")
		panic(http.ErrAbortHandler)
	}
	return nil
}

// names tells whether a condition names an ETag.
func names(condition, tag string) bool {
	for one := range strings.SplitSeq(condition, ",") {
		one = strings.TrimPrefix(strings.TrimSpace(one), "W/")
		if one == "*" || strings.Trim(one, `"`) == strings.Trim(tag, `"`) {
			return true
		}
	}
	return false
}

// span reads a Range of one part, as the bytes from a to b, not with b. One that is not understood asks for the whole.
func span(text string, size int64) (a, b int64, part, past bool) {
	text, ok := strings.CutPrefix(text, "bytes=")
	first, last, two := strings.Cut(text, "-")
	if !ok || !two {
		return 0, 0, false, false
	}
	n := func(s string) (int64, bool) {
		v, err := strconv.ParseInt(s, 10, 64)
		return v, err == nil && v >= 0 && s[0] != '+'
	}
	if first == "" {
		if b, ok = n(last); !ok {
			return 0, 0, false, false
		}
		return max(size-b, 0), size, true, b == 0 || size == 0
	}
	if a, ok = n(first); !ok {
		return 0, 0, false, false
	}
	b = size
	if last != "" {
		if b, ok = n(last); !ok || b < a {
			return 0, 0, false, false
		}
		b = min(b, size-1) + 1
	}
	return a, b, true, a >= size
}

// bucket answers what is about a whole space: whether it is there, and the list of its objects.
func (h *Handlers) bucket(w http.ResponseWriter, r *http.Request, _ *sign.Signed) error {
	if r.Method == http.MethodGet && r.URL.Query().Has("uploads") {
		return h.uploads(w, r)
	}
	if r.Method == http.MethodGet && r.URL.Query().Has("lifecycle") {
		return h.age(w, r)
	}
	q, err := asks(r, "list-type", "prefix", "delimiter", "max-keys", "continuation-token", "start-after", "encoding-type", "fetch-owner")
	if err != nil {
		return err
	}
	if r.Method == http.MethodHead {
		if _, err := h.reader(r); err != nil {
			return err
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}
	if q.Get("list-type") != "2" {
		return notSupported("The only list is that of ListObjectsV2.")
	}
	return h.list(w, r, q)
}

func invalid(name string) error {
	return refuse(http.StatusBadRequest, "InvalidArgument", "The parameter "+name+" is wrong.")
}
