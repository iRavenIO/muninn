package store

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// maxList is the largest part `changes`: a hundred changes with paths as long as they may be.
const maxList = 256 << 10

func (h *Handlers) writer(r *http.Request) (*who.Writer, []space.Option, error) {
	var opts []space.Option
	if keys := r.Header.Values("Idempotency-Key"); len(keys) > 0 {
		k := keys[0]
		if len(keys) > 1 || len(k) < 1 || len(k) > 128 || strings.ContainsFunc(k, func(c rune) bool { return c < '!' || c > '~' }) {
			return nil, nil, httpx.Invalid("Idempotency-Key")
		}
		opts = []space.Option{space.Idempotent(k)}
	}
	a, err := h.Gate.Resolve(r.Context(), credential.From(r.Context()), r.PathValue("space"), true)
	if err != nil {
		return nil, nil, err
	}
	w, err := a.Write()
	return w, opts, err
}

// done is what one commit left: the files it changed, as they are now.
type done struct {
	Commit uint64
	Files  []file
}

// commit writes the changes, and after the commit removes the objects of the files it purged.
func (h *Handlers) commit(r *http.Request, w *who.Writer, changes []space.Change, opts []space.Option) (done, error) {
	n, results, err := w.Commit(r.Context(), changes, opts...)
	if err != nil {
		return done{}, err
	}
	var purged []string
	for _, c := range changes {
		if c.Op == domain.OpPurge {
			purged = append(purged, c.FileID)
		}
	}
	if len(purged) > 0 {
		if err := w.Forget(r.Context(), purged); err != nil {
			return done{}, err
		}
	}
	st, err := w.State(r.Context())
	if err != nil {
		return done{}, err
	}
	out := done{n, []file{}}
	for _, res := range results {
		if f := st.Files[res.File]; f != nil {
			out.Files = append(out.Files, shownFile(f, res.Version))
		}
	}
	return out, nil
}

// one answers a commit of one change: the file, if it is still there, and the commit's number.
func (h *Handlers) one(w http.ResponseWriter, r *http.Request, wr *who.Writer, c space.Change, opts []space.Option, status int) error {
	got, err := h.commit(r, wr, []space.Change{c}, opts)
	if err != nil {
		return err
	}
	out := map[string]any{"commit": got.Commit}
	if len(got.Files) > 0 && c.Op != domain.OpDelete {
		out["file"] = got.Files[0]
	}
	return httpx.JSON(w, status, out)
}

// target gives the id of the file that a change is about.
func target(r *http.Request, w *who.Writer, id, path string) (string, error) {
	if path == "" {
		return id, nil
	}
	st, err := w.State(r.Context())
	if err != nil {
		return "", err
	}
	if f := find(st, path); f != nil {
		return f.ID, nil
	}
	return "", noFile()
}

// putTarget is target for a put: a base of 0 makes a file, and a base above it says that one is there.
func putTarget(r *http.Request, w *who.Writer, path string, base int) (string, error) {
	if base == 0 {
		return "", nil
	}
	id, err := target(r, w, "", path)
	if errs.Is(err, "file_not_found") {
		return "", errs.New("version_conflict", map[string]any{"version": 0})
	}
	return id, err
}

// mediaType keeps the type that was claimed, without its parameters.
func mediaType(claimed, field string) (string, error) {
	if claimed == "" {
		return "", nil
	}
	t, _, err := mime.ParseMediaType(claimed)
	if err != nil || len(t) > 255 {
		return "", httpx.Invalid(field)
	}
	return t, nil
}

func (h *Handlers) putFile(w http.ResponseWriter, r *http.Request) error {
	_, path, err := fileRef(r)
	if err != nil {
		return err
	}
	if path == "" {
		// A file is written by its path: an id names one that is there already, and says nothing of where.
		return httpx.Invalid("file")
	}
	base, ok := number(r.Header.Get("odin-base"))
	if !ok || base > 1<<31 {
		return httpx.Invalid("odin-base")
	}
	// Without its length a body cannot be held to it, nor refused before it comes.
	if r.ContentLength < 0 {
		return httpx.Invalid("Content-Length")
	}
	kind := r.Header.Get("odin-kind")
	if kind != "" && !slices.Contains(domain.Kinds(), kind) {
		return httpx.Invalid("odin-kind")
	}
	media, err := mediaType(r.Header.Get("Content-Type"), "Content-Type")
	if err != nil {
		return err
	}
	var named []string
	for _, v := range r.Header.Values("odin-refs") {
		if v != "" {
			named = append(named, strings.Split(v, ",")...)
		}
	}
	wr, opts, err := h.writer(r)
	if err != nil {
		return err
	}
	refs, err := h.stated(r, wr, named, "odin-refs")
	if err != nil {
		return err
	}
	id, err := putTarget(r, wr, path, int(base))
	if err != nil {
		return err
	}
	status := http.StatusOK
	if base == 0 {
		status = http.StatusCreated
	}
	return h.one(w, r, wr, space.Change{Op: domain.OpPut, FileID: id, Path: path, Kind: kind, MediaType: media,
		Base: int(base), Body: r.Body, Size: r.ContentLength, StatedRefs: refs}, opts, status)
}

func (h *Handlers) move(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Path string `json:"path"`
		Base *int   `json:"base"`
	}
	id, path, err := fileRef(r)
	if err != nil {
		return err
	}
	if err := httpx.Decode(r, &body, 8<<10); err != nil {
		return err
	}
	if body.Base == nil {
		return httpx.Invalid("base")
	}
	wr, opts, err := h.writer(r)
	if err != nil {
		return err
	}
	if id, err = target(r, wr, id, path); err != nil {
		return err
	}
	return h.one(w, r, wr, space.Change{Op: domain.OpMove, FileID: id, Path: body.Path, Base: *body.Base}, opts, http.StatusOK)
}

func (h *Handlers) deleteFile(w http.ResponseWriter, r *http.Request) error {
	id, path, err := fileRef(r)
	if err != nil {
		return err
	}
	base, ok := number(r.Header.Get("odin-base"))
	if !ok || base > 1<<31 {
		return httpx.Invalid("odin-base")
	}
	op := domain.OpDelete
	switch r.URL.Query().Get("purge") {
	case "true":
		op = domain.OpPurge
	case "", "false":
	default:
		return httpx.Invalid("purge")
	}
	wr, opts, err := h.writer(r)
	if err != nil {
		return err
	}
	if id, err = target(r, wr, id, path); err != nil {
		return err
	}
	return h.one(w, r, wr, space.Change{Op: op, FileID: id, Base: int(base)}, opts, http.StatusOK)
}

func (h *Handlers) restore(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Base    *int `json:"base"`
		Version *int `json:"version"`
	}
	id, path, err := fileRef(r)
	if err != nil {
		return err
	}
	if err := httpx.Decode(r, &body, 1<<10); err != nil {
		return err
	}
	if body.Base == nil {
		return httpx.Invalid("base")
	}
	c := space.Change{Op: domain.OpRestore, Base: *body.Base}
	if body.Version != nil {
		if *body.Version < 1 {
			return httpx.Invalid("version")
		}
		c.Version = *body.Version
	}
	wr, opts, err := h.writer(r)
	if err != nil {
		return err
	}
	if c.FileID, err = target(r, wr, id, path); err != nil {
		return err
	}
	return h.one(w, r, wr, c, opts, http.StatusOK)
}

// entry is one change of the part `changes`.
type entry struct {
	Op        string   `json:"op"`
	File      string   `json:"file"`
	Path      string   `json:"path"`
	Base      *int     `json:"base"`
	Part      string   `json:"part"`
	Size      *int64   `json:"size"`
	Kind      string   `json:"kind"`
	MediaType string   `json:"media_type"`
	Version   int      `json:"version"`
	Refs      []string `json:"refs"`
}

// check refuses an entry that says more or less than its op needs.
func (e entry) check() error {
	put := e.Op == domain.OpPut
	switch {
	case !slices.Contains([]string{domain.OpPut, domain.OpMove, domain.OpDelete, domain.OpRestore, domain.OpPurge}, e.Op):
		return httpx.Invalid("op")
	case e.Base == nil || *e.Base < 0:
		return httpx.Invalid("base")
	case e.Refs != nil && !put:
		return httpx.Invalid("refs")
	case e.Version != 0 && (e.Op != domain.OpRestore || e.Version < 1):
		return httpx.Invalid("version")
	case put && (e.Part == "" || e.Size == nil || *e.Size < 0):
		// The length of each body is said, so that it is held to it and refused before it comes.
		return httpx.Invalid("size")
	case !put && (e.Part != "" || e.Size != nil || e.Kind != "" || e.MediaType != ""):
		return httpx.Invalid("part")
	case e.Kind != "" && !slices.Contains(domain.Kinds(), e.Kind):
		return httpx.Invalid("kind")
	// A move names the file by its id, and path is where it goes; every other change names it by one of the two.
	case e.Op == domain.OpMove && (e.File == "" || e.Path == ""):
		return httpx.Invalid("file")
	case e.Op != domain.OpMove && (e.File == "") == (e.Path == ""):
		return httpx.Invalid("file")
	case e.File != "" && !domain.ValidFile(e.File):
		return noFile()
	}
	return nil
}

// bodies gives the parts of a request, one for each put, in the order of the list. Nothing is read ahead.
type bodies struct {
	from *multipart.Reader
	left int // puts whose part is still to come
}

var errParts = errors.New("store: the parts are not those that the list names")

// end says that no part follows.
func (b *bodies) end() error {
	if _, err := b.from.NextRawPart(); err != io.EOF {
		return errParts
	}
	return nil
}

// body is the part of one put, held to the length that was said of it.
type body struct {
	all  *bodies
	name string
	left int64
	part io.Reader
}

func (b *body) Read(p []byte) (int, error) {
	if b.part == nil {
		part, err := b.all.from.NextRawPart()
		if err != nil || part.FormName() != b.name {
			return 0, errParts
		}
		b.part = part
		b.all.left--
	}
	n, err := b.part.Read(p)
	if b.left -= int64(n); b.left < 0 {
		return n, errParts
	}
	if err == io.EOF {
		if b.left > 0 {
			return n, errParts
		}
		// After the last one, before anything can be committed.
		if b.all.left == 0 {
			if extra := b.all.end(); extra != nil {
				return n, extra
			}
		}
	}
	return n, err
}

// changes reads the part `changes`, the first of the request.
func changes(from *multipart.Reader) ([]entry, error) {
	part, err := from.NextRawPart()
	if err != nil || part.FormName() != "changes" {
		return nil, httpx.Invalid("changes")
	}
	raw, err := io.ReadAll(io.LimitReader(part, maxList+1))
	if err != nil {
		return nil, errs.New("invalid_request")
	}
	if len(raw) > maxList {
		return nil, errs.New("invalid_request", map[string]any{"field": "changes", "max_bytes": maxList})
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	var list []entry
	if d.Decode(&list) != nil {
		return nil, httpx.Invalid("changes")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, httpx.Invalid("changes")
	}
	if len(list) == 0 || len(list) > domain.MaxChanges {
		return nil, errs.New("invalid_request", map[string]any{"field": "changes", "max": domain.MaxChanges})
	}
	for i, e := range list {
		if err := e.check(); err != nil {
			return nil, err
		}
		if e.Part != "" && slices.ContainsFunc(list[:i], func(o entry) bool { return o.Part == e.Part }) {
			return nil, httpx.Invalid("part")
		}
	}
	return list, nil
}

// commits writes several changes, all or nothing.
func (h *Handlers) commits(w http.ResponseWriter, r *http.Request) error {
	wr, opts, err := h.writer(r)
	if err != nil {
		return err
	}
	from, err := r.MultipartReader()
	if err != nil {
		return httpx.Invalid("Content-Type")
	}
	list, err := changes(from)
	if err != nil {
		return err
	}
	all := &bodies{from: from}
	out := make([]space.Change, len(list))
	for i, e := range list {
		c := space.Change{Op: e.Op, FileID: e.File, Path: e.Path, Kind: e.Kind, Base: *e.Base, Version: e.Version}
		switch e.Op {
		case domain.OpPut:
			if c.MediaType, err = mediaType(e.MediaType, "media_type"); err != nil {
				return err
			}
			if c.StatedRefs, err = h.stated(r, wr, e.Refs, "refs"); err != nil {
				return err
			}
			c.Size, c.Body = *e.Size, &body{all: all, name: e.Part, left: *e.Size}
			all.left++
			if e.Path != "" {
				c.FileID, err = putTarget(r, wr, e.Path, *e.Base)
			}
		case domain.OpMove:
		default:
			c.FileID, err = target(r, wr, e.File, e.Path)
			c.Path = ""
		}
		if err != nil {
			return err
		}
		out[i] = c
	}
	if all.left == 0 && all.end() != nil {
		return httpx.Invalid("part")
	}
	got, err := h.commit(r, wr, out, opts)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"commit": got.Commit, "files": got.Files})
}
