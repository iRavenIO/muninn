package data

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

// Search in one space. What is found is held against the state of the space in this moment: the
// index may be behind, and what is deleted since is not told.

const (
	modeHybrid  = "hybrid"
	modeWords   = "words"
	modeMeaning = "meaning"

	usualHits    = 10
	maxQuestion  = 2000 // characters
	maxAskedTags = 16
	// hybridWait is how long a search that also has the words waits for the vector of its question.
	hybridWait = 10 * time.Second
	otherAlert = "muninn.embed.changed"
	// callPause is how long searches leave Huginn alone after a call that failed.
	callPause = 10 * time.Second
)

// looking is one search.
type looking struct {
	q, mode string
	keep    func(*domain.File) bool
	of      func(*domain.State) // when keep has to know the state that is searched, it is told it first
	vector  []byte              // of the question, once it was asked for
	dead    bool                // no vector is to be had
}

// outcome is what it gave.
type outcome struct {
	hits    []search.Hit
	files   map[string]*domain.File
	commit  uint64
	meaning bool
	// incomplete says that the index has stopped at its largest size.
	incomplete bool
}

// told adds to an answer what is said only when it is so.
func (o outcome) told(answer map[string]any) map[string]any {
	if o.incomplete {
		answer["incomplete"] = true
	}
	return answer
}

// texts reads a list of texts, each held to check.
func texts(to *[]string, most int, check func(string) bool) field {
	return func(d *jsontext.Decoder) error {
		*to = []string{}
		return array(d, most, func(d *jsontext.Decoder) error {
			s := ""
			if err := text(&s)(d); err != nil {
				return err
			}
			if !check(s) {
				return errKind
			}
			*to = append(*to, s)
			return nil
		})
	}
}

func question(q string) error {
	if n := utf8.RuneCountInString(q); strings.TrimSpace(q) == "" || n > maxQuestion {
		return httpx.Invalid("q")
	}
	return nil
}

func hitsAsked(k int) error {
	if k < 1 || k > search.Hits {
		return httpx.Invalid("k")
	}
	return nil
}

// tagged says whether a file has all the tags; capitals do not count, as in a note.
func tagged(f *domain.File, tags []string) bool {
	for _, t := range tags {
		if !slices.ContainsFunc(f.Tags, func(has string) bool { return strings.EqualFold(has, t) }) {
			return false
		}
	}
	return true
}

func aTag(s string) bool { return s != "" && len(s) <= maxTagKey }

func (h *Handlers) search(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	body, err := h.read(w, r, p, maxDescribeBody)
	if err != nil {
		return err
	}
	q, prefix, mode, k := "", "", modeHybrid, usualHits
	var kinds, tags []string
	if err := decode(body, map[string]field{"q": text(&q), "k": number(&k), "prefix": text(&prefix), "mode": text(&mode),
		"kinds": texts(&kinds, 5, func(s string) bool { return slices.Contains(domain.Kinds(), s) }),
		"tags":  texts(&tags, maxAskedTags, aTag)}); err != nil {
		return err
	}
	if err := question(q); err != nil {
		return err
	}
	if err := hitsAsked(k); err != nil {
		return err
	}
	if !slices.Contains([]string{modeHybrid, modeWords, modeMeaning}, mode) {
		return httpx.Invalid("mode")
	}
	ctx, stop, told := h.timed(r.Context(), 0)
	defer stop()
	got, err := h.find(ctx, r, a, p, &looking{q: q, mode: mode, keep: func(f *domain.File) bool {
		return strings.HasPrefix(f.Path, prefix) && (len(kinds) == 0 || slices.Contains(kinds, f.Kind)) && tagged(f, tags)
	}})
	if err != nil {
		return told(err)
	}
	p.keep(0)
	type hit struct {
		File    string  `json:"file"`
		Path    string  `json:"path"`
		Version int     `json:"version"`
		Heading string  `json:"heading"`
		Text    string  `json:"text"`
		Score   float64 `json:"score"`
	}
	out := []hit{}
	for _, x := range got.hits[:min(k, len(got.hits))] {
		out = append(out, hit{x.File, got.files[x.File].Path, x.Version, x.Heading, x.Text, x.Score})
	}
	return httpx.JSON(w, http.StatusOK, got.told(map[string]any{"hits": out, "commit": got.commit, "meaning": got.meaning}))
}

// find searches the space of a. For a member it is one opening, of the search index and of nothing else. When the index
// is written anew meanwhile, its old files are gone: then it begins again.
func (h *Handlers) find(ctx context.Context, r *http.Request, a who.Access, p *place, l *looking) (outcome, error) {
	rd, err := a.Read(ctx, who.Opening{Route: r.Pattern, Query: "search"})
	if err != nil {
		return outcome{}, err
	}
	for round := 1; ; round++ {
		out, err := h.findOnce(ctx, rd, p, l)
		if err == nil || round == readRounds || ctx.Err() != nil || !errs.Is(err, "file_not_found") && !errs.Is(err, "internal_error") {
			return out, err
		}
		p.keep(0)
	}
}

func (h *Handlers) findOnce(ctx context.Context, rd *who.Reader, p *place, l *looking) (outcome, error) {
	// Before the state: what this says of a commit is then so in the state too, or the state is older.
	entry, _, err := h.Gate.Spaces.Cache.Get(ctx, search.SeenKey(rd.Owner()))
	if err != nil {
		entry = "" // the index itself says of which commit it is
	}
	st, err := rd.State(ctx)
	if err != nil {
		return outcome{}, err
	}
	out := outcome{files: map[string]*domain.File{}, commit: search.SeenHead(entry)}
	// A cache that does not answer says nothing of it; the service `index` marks the space again.
	if _, full, err := h.Gate.Spaces.Cache.Get(ctx, search.FullKey(rd.Owner())); err == nil {
		out.incomplete = full
	}
	if out.commit > st.Head {
		out.commit = 0
	}
	if l.mode == modeMeaning && h.Embed.Set() == "" {
		return out, errs.New("embed_unavailable")
	}
	file := st.At(domain.SearchFile)
	if file == nil {
		// A space without a text has no index, and never gets one.
		if l.mode == modeMeaning && slices.ContainsFunc(slices.Collect(maps.Values(st.Files)), search.Indexed) {
			return out, noVectors("not_ready")
		}
		return out, nil
	}
	if l.of != nil {
		l.of(st)
	}
	for _, f := range st.Files {
		if search.Indexed(f) && l.keep(f) {
			out.files[f.ID] = f
		}
	}
	set, err := h.meaning(ctx, rd, vec.FolderAt(st, domain.SearchCollection), l)
	if err != nil {
		return out, err
	}
	v := file.Versions[len(file.Versions)-1]
	need := sqlbox.ReadNeed(v.Size)
	if set != nil {
		need += set.Memory(set.Width) + 2*vec.AnswerNeed(search.Hits, set.Width)
	}
	if err := p.take(ctx, need, h.statementMemory); err != nil {
		return out, err
	}
	body, err := rd.OpenKept(ctx, v)
	if err != nil {
		return out, err
	}
	t, err := sqlbox.Load(body, v.Size)
	_ = body.Close()
	if err != nil {
		return out, err
	}
	defer t.Close()
	if h.opened != nil {
		h.opened()
	}
	within, stop := sqlbox.Within(ctx, h.QueryTime())
	defer stop()
	d, err := sqlbox.OpenRead(within, t)
	if err != nil {
		return out, own(err)
	}
	defer d.Close()
	meta, err := search.ReadMeta(within, d)
	if err != nil {
		return out, own(err)
	}
	// An index that is built anew has no commit until it holds the whole space; what the cache says is of the one before.
	if meta.Commit == 0 {
		out.commit = 0
	} else {
		out.commit = max(out.commit, meta.Commit)
	}
	if set == nil && l.mode == modeMeaning {
		if err := unmade(within, d, st, meta, h.Embed.Set()); err != nil {
			return out, err
		}
	}
	there := func(id string, version int) bool { f := out.files[id]; return f != nil && f.Has(version) }
	var lists [][]search.Piece
	if l.mode != modeMeaning {
		words, err := search.Words(within, d, l.q, there)
		if err != nil {
			return out, own(err)
		}
		lists = append(lists, words)
	}
	if set != nil {
		out.meaning = true
		near, err := set.NearestOf(ctx, l.vector, search.Hits, nil, func(id []byte) bool {
			name, _, _ := bytes.Cut(id, []byte(":"))
			return out.files[string(name)] != nil
		})
		if err != nil {
			return out, err
		}
		var pieces []search.Piece
		before := 0.0
		for _, n := range near {
			id, seq := search.FileOf(n.ID)
			x, ok, err := search.At(within, d, search.RowOf(n), id, seq)
			if err != nil {
				return out, own(err)
			}
			if ok && there(x.File, x.Version) {
				now := n.Distance
				x.Level = len(pieces) > 0 && now == before
				before = now
				pieces = append(pieces, x)
			}
		}
		lists = append(lists, pieces)
	}
	out.hits = search.Fuse(lists...)
	return out, nil
}

// own turns what a statement of Muninn's own is refused for into a fault of the file: the caller wrote no SQL.
func own(err error) error {
	if errs.Is(err, "sql_refused") {
		return errs.New("internal_error")
	}
	return err
}

// unmade says why an index has no vectors, to one who asked for the meaning alone: such a caller is not given nothing as
// if nothing matched. Where there is nothing to make vectors of, it says nothing, and there are no hits. The other modes
// say in their answer that the meaning is missing.
func unmade(ctx context.Context, d *sqlbox.DB, st *domain.State, meta search.Meta, name string) error {
	done := map[string]int{}
	pieces, waiting := false, false
	for _, q := range []struct {
		sql string
		row func(sqlbox.Row)
	}{
		{"SELECT file, version FROM done", func(r sqlbox.Row) { done[string(r.Bytes(0))] = int(r.Int(1)) }},
		{"SELECT 1 FROM piece LIMIT 1", func(sqlbox.Row) { pieces = true }},
		{"SELECT 1 FROM pending_embed LIMIT 1", func(sqlbox.Row) { waiting = true }},
	} {
		if err := d.Each(ctx, sqlbox.Stmt{SQL: q.sql}, func(r sqlbox.Row) bool { q.row(r); return true }); err != nil {
			return own(err)
		}
	}
	texts, followed := false, true
	for id, f := range st.Files {
		if search.Indexed(f) {
			texts = true
			v, ok := done[id]
			followed = followed && ok && v == f.Newest()
		}
	}
	switch {
	case !texts:
		return nil
	case pieces && meta.EmbedName != "" && meta.EmbedName != name:
		return noVectors("changed") // nothing is made until the owner orders the index anew
	// Pieces without a name were indexed before there was one: the index service still has to set them to wait.
	case !followed || waiting || pieces && meta.EmbedName == "":
		return noVectors("not_ready")
	}
	return nil
}

func noVectors(reason string) error {
	return errs.New("embed_unavailable", map[string]any{"reason": reason})
}

// meaning gives the vectors of the index to search in, with the vector of the question in l, or nil when there is no
// search by meaning. Only a caller who asked for that alone is told why.
func (h *Handlers) meaning(ctx context.Context, rd *who.Reader, f vec.Folder, l *looking) (*vec.Set, error) {
	name := h.Embed.Set()
	if l.mode == modeWords || l.dead || name == "" || !f.Live() {
		return nil, nil
	}
	set, err := h.set(ctx, rd, f)
	if err != nil {
		return nil, err
	}
	no := func(err error) (*vec.Set, error) {
		if l.mode == modeMeaning {
			return nil, err
		}
		l.dead = true
		return nil, nil
	}
	if set.What.EmbedName != name {
		h.otherVectors(ctx, rd.Owner())
		return no(errs.New("embed_unavailable", map[string]any{"reason": "changed"}))
	}
	if l.vector == nil {
		if h.Gate.Clock.Now().UnixNano() < h.callAfter.Load() {
			return no(errs.New("store_unavailable", map[string]any{"store": "embedding", "reason": "away"}))
		}
		within := ctx
		if l.mode == modeHybrid {
			var stop context.CancelFunc
			within, stop = context.WithTimeout(ctx, hybridWait)
			defer stop()
		}
		got, err := h.Embed.Embed(within, embed.Query, []string{l.q})
		if errors.Is(err, embed.ErrInput) {
			err = httpx.Invalid("q")
		}
		if err != nil {
			// Not when the caller went away: that says nothing of Huginn.
			if ctx.Err() == nil && (errs.Is(err, "store_unavailable") || errors.Is(err, context.DeadlineExceeded)) {
				h.callAfter.Store(h.Gate.Clock.Now().Add(callPause).UnixNano())
			}
			return no(err)
		}
		if got.Name != name || got.Dimension != set.What.Dimension {
			h.otherVectors(ctx, rd.Owner())
			return no(errs.New("embed_unavailable", map[string]any{"reason": "changed"}))
		}
		l.vector = got.List[0]
	}
	return set, nil
}

// otherVectors tells the owner that the embedding name no longer gives what a collection was made with.
func (h *Handlers) otherVectors(ctx context.Context, space string) {
	alert.Teller{Cache: h.Gate.Spaces.Cache, Queue: h.Gate.Queue, Clock: h.Gate.Clock}.Raise(ctx, otherAlert+"."+space, "critical", alert.Daily,
		map[string]any{"space": space})
}
