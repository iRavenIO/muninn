package store

import (
	"cmp"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// The most stated references of one version that a request may name, and of them into other spaces: each of those is
// an opening of another space, for the writer and later for every reader.
const (
	maxStated = 1000
	maxRemote = 100
)

// stated reads the references a caller states and holds each to a file that the writer may
// read. A file of this space is looked for when the commit is made; one of another space here, through the gate. Why
// one is refused is not told: it would say what is in a space.
func (h *Handlers) stated(r *http.Request, w *who.Writer, named []string, field string) ([]domain.Ref, error) {
	if len(named) > maxStated {
		return nil, httpx.Invalid(field)
	}
	var out []domain.Ref
	var elsewhere *who.Elsewhere
	seen, remote := map[string]bool{}, 0
	for _, to := range named {
		to = strings.TrimSpace(to)
		space, file, version, isRemote := domain.Remote(to)
		switch {
		case isRemote && space == w.Owner():
			// A version is named only of a file of another space.
			if version != 0 {
				return nil, httpx.Invalid(field)
			}
			to, isRemote = file, false
		case !isRemote && !domain.ValidFile(to):
			return nil, httpx.Invalid(field)
		}
		if seen[to] {
			continue
		}
		seen[to] = true
		if isRemote {
			if remote++; remote > maxRemote {
				return nil, httpx.Invalid(field)
			}
			if elsewhere == nil {
				elsewhere = h.Gate.Elsewhere(credential.From(r.Context()), r.Pattern)
			}
			f, _, _, err := elsewhere.File(r.Context(), space, file, version)
			if err != nil {
				return nil, err
			}
			if f == nil {
				return nil, httpx.Invalid(field)
			}
		}
		out = append(out, domain.Ref{How: domain.RefStated, To: to})
	}
	return out, nil
}

// reference is one reference as a route tells it: File in out and in, From among the open ones.
type reference struct {
	How     string `json:"how"`
	File    *file  `json:"file"`
	Space   string `json:"space,omitempty"`
	Name    string `json:"name"`
	Heading string `json:"heading"`
	Broken  bool   `json:"broken"`
	Hidden  bool   `json:"hidden"`
}

// around reads the space for the file {file} names and what stands around it. A member's opening of one file gives
// that file alone, and what a reference goes to is another: the listing is then opened as well, and recorded.
func (h *Handlers) around(r *http.Request) (*domain.State, *domain.File, error) {
	id, path, err := fileRef(r)
	if err != nil {
		return nil, nil, err
	}
	a, err := h.Gate.Resolve(r.Context(), credential.From(r.Context()), r.PathValue("space"), true)
	if err != nil {
		return nil, nil, err
	}
	rd, err := a.Read(r.Context(), who.Opening{Route: r.Pattern, File: id, Path: path})
	if err == nil && a.Records() {
		rd, err = a.Read(r.Context(), who.Opening{Route: r.Pattern})
	}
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
	return st, f, nil
}

func (h *Handlers) refsOut(w http.ResponseWriter, r *http.Request) error {
	st, f, err := h.around(r)
	if err != nil {
		return err
	}
	elsewhere := h.Gate.Elsewhere(credential.From(r.Context()), r.Pattern)
	out := []reference{}
	for _, ref := range f.Refs {
		one := reference{How: ref.How, Name: ref.Name, Heading: ref.Heading}
		space, id, version, remote := domain.Remote(ref.To)
		switch {
		case remote:
			t, hidden, own, err := elsewhere.File(r.Context(), space, id, version)
			if err != nil {
				return err
			}
			switch {
			case hidden:
				one = reference{How: ref.How, Hidden: true}
			case own: // like a name that does not exist: not even the space
			case t == nil:
				one.Space, one.Broken = space, true
			default:
				s := shownFile(t, cmp.Or(version, t.Newest()))
				one.Space, one.File = space, &s
			}
		case ref.To != "" && !ofMuninn(st, ref):
			t := st.Files[ref.To]
			one.Broken = t == nil || t.DeletedAt != nil
			if t != nil {
				s := shownFile(t, t.Newest())
				one.File = &s
			}
		}
		out = append(out, one)
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"refs": out, "unread": append([]string{}, f.Unread...)})
}

// ofMuninn says whether a reference goes to a file of this space that is Muninn's own. No link is bound to one, but
// a space may hold one that was bound before that rule. Such a one is told like a name that does not exist. When the
// file is gone for good, as an index is that was built anew, the name that was written tells: it says Muninn's folder, or
// it is the bare name that the index was once found by.
func ofMuninn(st *domain.State, ref domain.Ref) bool {
	if _, _, _, remote := domain.Remote(ref.To); ref.To == "" || remote {
		return false
	}
	if t := st.Files[ref.To]; t != nil {
		return domain.Own(t.Path)
	}
	name := strings.TrimPrefix(path.Clean("/"+ref.Name), "/")
	index := path.Base(domain.SearchFile)
	return domain.Own(name) || strings.EqualFold(name, index) || strings.EqualFold(name, strings.TrimSuffix(index, path.Ext(index)))
}

// dangling says whether a written link is told as open: it points at nothing, or at a file of Muninn's own.
func dangling(st *domain.State, ref domain.Ref) bool {
	return ref.To == "" || ref.Name != "" && ofMuninn(st, ref)
}

// openFiles are the files with a link that is told as open, each once.
func openFiles(st *domain.State) []string {
	ids := map[string]bool{}
	for _, id := range st.OpenFiles() {
		ids[id] = true
	}
	for _, to := range st.Targets() {
		if t := st.Files[to]; t != nil && !domain.Own(t.Path) {
			continue
		}
		for _, from := range st.Backlinks(to) {
			if f := st.Files[from]; !ids[from] && f != nil &&
				slices.ContainsFunc(f.Refs, func(r domain.Ref) bool { return dangling(st, r) }) {
				ids[from] = true
			}
		}
	}
	return slices.Collect(maps.Keys(ids))
}

// window is the page of the files that have something to tell, by path: each is told whole. The files are those that
// the state's indexes name, so that the cost is by what there is to tell and not by the files of the space. Muninn's
// own files are never among them.
func window(r *http.Request, st *domain.State, ids []string) (files []*domain.File, next *string, err error) {
	page, err := httpx.ReadPage(r)
	if err != nil {
		return nil, nil, err
	}
	var after [2]string // the path and the id of the last one given
	if v := r.URL.Query().Get("after"); v != "" {
		if err := httpx.DecodeCursor(v, &after); err != nil {
			return nil, nil, err
		}
	}
	order := func(a *domain.File, path, id string) int {
		return cmp.Or(strings.Compare(a.Path, path), strings.Compare(a.ID, id))
	}
	for _, id := range ids {
		if f := st.Files[id]; f != nil && f.DeletedAt == nil && !domain.Own(f.Path) && order(f, after[0], after[1]) > 0 {
			files = append(files, f)
		}
	}
	slices.SortFunc(files, func(a, b *domain.File) int { return order(a, b.Path, b.ID) })
	if len(files) > page.Limit {
		files = files[:page.Limit]
		c := httpx.EncodeCursor([2]string{files[len(files)-1].Path, files[len(files)-1].ID})
		next = &c
	}
	return files, next, nil
}

func (h *Handlers) refsIn(w http.ResponseWriter, r *http.Request) error {
	st, f, err := h.around(r)
	if err != nil {
		return err
	}
	from, next, err := window(r, st, st.Backlinks(f.ID))
	if err != nil {
		return err
	}
	out := []reference{}
	for _, src := range from {
		s := shownFile(src, src.Newest())
		for _, ref := range src.Refs {
			if ref.To == f.ID {
				out = append(out, reference{How: ref.How, File: &s, Name: ref.Name, Heading: ref.Heading})
			}
		}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"refs": out, "next_after": next})
}

func (h *Handlers) refsOpen(w http.ResponseWriter, r *http.Request) error {
	rd, err := h.reader(r, who.Opening{})
	if err != nil {
		return err
	}
	st, err := rd.State(r.Context())
	if err != nil {
		return err
	}
	files, next, err := window(r, st, openFiles(st))
	if err != nil {
		return err
	}
	type open struct {
		From file   `json:"from"`
		Name string `json:"name"`
	}
	out := []open{}
	for _, f := range files {
		s, seen := shownFile(f, f.Newest()), map[string]bool{}
		for _, ref := range f.Refs {
			if dangling(st, ref) && !seen[ref.Name] {
				seen[ref.Name] = true
				out = append(out, open{s, ref.Name})
			}
		}
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"refs": out, "next_after": next})
}
