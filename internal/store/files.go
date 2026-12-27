package store

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/show"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// file is what a route says of a file.
type file = show.File

func shownFile(f *domain.File, n int) file { return show.Of(f, n) }

func noFile() error { return errs.New("file_not_found") }

// fileRef reads {file}: a file's id, or path: and the path.
func fileRef(r *http.Request) (id, path string, err error) {
	v := r.PathValue("file")
	if p, ok := strings.CutPrefix(v, "path:"); ok && p != "" {
		return "", p, nil
	}
	if domain.ValidFile(v) {
		return v, "", nil
	}
	return "", "", noFile()
}

// find is At, and else the file that went to the trash from there last, so that a repeated request about it
// still finds it.
func find(st *domain.State, path string) *domain.File {
	if f := st.At(path); f != nil {
		return f
	}
	var found *domain.File
	for _, id := range slices.Sorted(maps.Keys(st.Files)) {
		f := st.Files[id]
		if f.DeletedAt != nil && f.Path == path && (found == nil || f.DeletedAt.After(*found.DeletedAt)) {
			found = f
		}
	}
	return found
}

// reader resolves the space for its content and reads it; for a member the record is written here.
func (h *Handlers) reader(r *http.Request, o who.Opening) (*who.Reader, error) {
	a, err := h.Gate.Resolve(r.Context(), credential.From(r.Context()), r.PathValue("space"), true)
	if err != nil {
		return nil, err
	}
	o.Route = r.Pattern
	return a.Read(r.Context(), o)
}

// opened reads the space for the one file that {file} names.
func (h *Handlers) opened(r *http.Request) (*who.Reader, *domain.File, error) {
	id, path, err := fileRef(r)
	if err != nil {
		return nil, nil, err
	}
	rd, err := h.reader(r, who.Opening{File: id, Path: path})
	if err != nil {
		return nil, nil, err
	}
	st, err := rd.State(r.Context())
	if err != nil {
		return nil, nil, err
	}
	f := st.Files[id]
	if path != "" {
		f = st.At(path)
	}
	if f == nil || domain.Own(f.Path) {
		return nil, nil, noFile()
	}
	return rd, f, nil
}

func (h *Handlers) spaces(w http.ResponseWriter, r *http.Request) error {
	got, err := h.Gate.List(r.Context(), credential.From(r.Context()))
	if err != nil {
		return err
	}
	type listed struct {
		ID    string `json:"id,omitempty"`
		User  string `json:"user,omitempty"`
		Kind  string `json:"kind"`
		Name  string `json:"name"`
		Read  bool   `json:"read"`
		Write bool   `json:"write"`
	}
	out := make([]listed, len(got))
	for i, s := range got {
		out[i] = listed{ID: s.ID, Kind: s.Kind, Name: s.Name, Read: s.Read, Write: s.Write}
		if s.Kind == "user" {
			out[i].ID, out[i].User = "", s.ID
		}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"spaces": out})
}

func (h *Handlers) space(w http.ResponseWriter, r *http.Request) error {
	a, err := h.Gate.Resolve(r.Context(), credential.From(r.Context()), r.PathValue("space"), false)
	if err != nil {
		return err
	}
	n, err := a.Numbers(r.Context())
	if err != nil {
		return err
	}
	var changed *string
	if !n.Changed.IsZero() {
		at := n.Changed.UTC().Format(timeForm)
		changed = &at
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"kind": n.Kind, "files": n.Files, "bytes": n.Bytes,
		"limit_bytes": n.Limit, "head": n.Head, "changed_at": changed, "template": n.Template})
}

// list answers the files by path, a page at a time.
func (h *Handlers) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	page, err := httpx.ReadPage(r)
	if err != nil {
		return err
	}
	prefix, kind, trash := q.Get("prefix"), q.Get("kind"), q.Get("trash")
	if kind != "" && !slices.Contains(domain.Kinds(), kind) {
		return httpx.Invalid("kind")
	}
	if trash != "" && trash != "0" && trash != "1" {
		return httpx.Invalid("trash")
	}
	var after [2]string // the path and the id of the last one given
	if v := q.Get("after"); v != "" {
		if err := httpx.DecodeCursor(v, &after); err != nil {
			return err
		}
	}
	rd, err := h.reader(r, who.Opening{})
	if err != nil {
		return err
	}
	st, err := rd.State(r.Context())
	if err != nil {
		return err
	}
	order := func(a, b [2]string) int { return slices.Compare(a[:], b[:]) }
	var found []*domain.File
	for _, f := range st.Files {
		if !domain.Own(f.Path) && (f.DeletedAt != nil) == (trash == "1") && strings.HasPrefix(f.Path, prefix) && (kind == "" || f.Kind == kind) &&
			order([2]string{f.Path, f.ID}, after) > 0 {
			found = append(found, f)
		}
	}
	slices.SortFunc(found, func(a, b *domain.File) int { return order([2]string{a.Path, a.ID}, [2]string{b.Path, b.ID}) })
	var next *string
	if len(found) > page.Limit {
		found = found[:page.Limit]
		last := found[len(found)-1]
		c := httpx.EncodeCursor([2]string{last.Path, last.ID})
		next = &c
	}
	out := make([]file, len(found))
	for i, f := range found {
		out[i] = shownFile(f, f.Newest())
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"files": out, "next_after": next})
}

// facts answers what the listing says of one file, also of one in the trash.
func (h *Handlers) facts(w http.ResponseWriter, r *http.Request) error {
	_, f, err := h.opened(r)
	if err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, shownFile(f, f.Newest()))
}

func (h *Handlers) versions(w http.ResponseWriter, r *http.Request) error {
	_, f, err := h.opened(r)
	if err != nil {
		return err
	}
	type version struct {
		Version int    `json:"version"`
		Size    int64  `json:"size"`
		At      string `json:"at"`
		Author  string `json:"author"`
		Commit  uint64 `json:"commit"`
	}
	out := []version{}
	for _, v := range f.Versions {
		if !v.Removed {
			out = append(out, version{v.N, v.Size, v.At.UTC().Format(timeForm), v.Author, v.Commit})
		}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"versions": out})
}

// number reads a whole number of digits alone.
func number(s string) (int64, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}
