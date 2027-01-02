package data

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
)

// The bounds of collections.
const (
	maxCollections = 1_000 // of one space
	maxSegments    = 999   // of one collection, until they are merged; deletions may go moreMarks past it
	moreMarks      = 100

	maxUpload       = 32 << 20 // the bodies
	maxNearBody     = 512 << 10
	maxDeleteBody   = 2 << 20
	maxDescribeBody = 64 << 10

	// maxMarks is how large a segment of marks is made at most, and no larger than a file may be.
	maxMarks = 32 << 20

	// collectionTime is how long one request may work on a collection.
	collectionTime = time.Minute
	// rounds is how often a write starts again because the collection changed under it, readRounds how often a query does.
	rounds     = 20
	readRounds = 3
)

// errChanged ends a commit that was made from a state of the collection that is no longer its state.
var errChanged = errors.New("data: the collection changed")

// timed gives the context of the work on a collection, of whose time a part is spent already. told says of an error
// whether it is that time that ended.
func (h *Handlers) timed(ctx context.Context, spent time.Duration) (within context.Context, stop func(), told func(error) error) {
	within, cancel := context.WithTimeout(ctx, cmp.Or(h.within, collectionTime)-spent)
	return within, cancel, func(err error) error {
		if err != nil && within.Err() != nil && ctx.Err() == nil {
			return errs.New("store_unavailable", map[string]any{"reason": "too_slow"})
		}
		return err
	}
}

// described is a collection as a list or an answer shows it.
type described struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	Dimension int    `json:"dimension"`
	Distance  string `json:"distance"`
	Embed     bool   `json:"embed"`
	Items     *int   `json:"items,omitempty"`
	Segments  int    `json:"segments"`
	Bytes     int64  `json:"bytes"`
}

// damaged is a collection in a list whose description cannot be read. It has no id, so it is removed by its path.
type damaged struct {
	Path     string `json:"path"`
	Damaged  bool   `json:"damaged"`
	Segments int    `json:"segments"`
	Bytes    int64  `json:"bytes"`
}

func describe(f vec.Folder, c vec.Collection) described {
	return described{ID: c.ID, Path: f.Path, Dimension: c.Dimension, Distance: c.Distance, Embed: c.Embed,
		Segments: len(f.Segments), Bytes: f.Bytes()}
}

// folder finds the collection of this id in a state. One whose description cannot be read is not there. With remove it
// is looked for to be removed: then one that is being removed is found too, and one that is named by its path, for
// which nothing has to be read.
func (h *Handlers) folder(ctx context.Context, rd *who.Reader, st *domain.State, id string, remove bool) (vec.Folder, error) {
	if path, ok := strings.CutPrefix(id, "path:"); ok && remove {
		if domain.CheckPath(path, false) != nil {
			return vec.Folder{}, noFile() // Muninn's own among them
		}
		if f := vec.FolderAt(st, path); len(f.Files()) > 0 {
			return f, nil
		}
		return vec.Folder{}, noFile()
	}
	if !ids.Valid(id, domain.CollectionPrefix) {
		return vec.Folder{}, noFile()
	}
	all := slices.DeleteFunc(vec.Folders(st), func(f vec.Folder) bool { return f.File == nil || f.Removed && !remove })
	told, err := h.known.DescribeAll(ctx, rd.Owner(), all, rd.OpenKept)
	if err != nil {
		return vec.Folder{}, err
	}
	for i, t := range told {
		if t.Err == nil && t.What.ID == id {
			return all[i], nil
		}
		if t.Err != nil && !unreadable(t.Err) {
			err = t.Err // the one that is looked for may be behind it
		}
	}
	return vec.Folder{}, cmp.Or(err, noFile())
}

// unreadable is a description that is broken, which the log has told, or that went away in this moment.
func unreadable(err error) bool {
	return errs.Is(err, "internal_error") || errs.Is(err, "file_not_found")
}

// finding gives the collection that the request names to be read, with the number of the commit it was read at. For a
// member it is two openings: one to learn which file the id is, and one of that file, which the record then names.
func (h *Handlers) finding(ctx context.Context, r *http.Request, a who.Access) (*vec.Set, uint64, error) {
	rd, err := a.Read(ctx, who.Opening{Route: r.Pattern, Query: "collection"})
	if err != nil {
		return nil, 0, err
	}
	st, err := rd.State(ctx)
	if err != nil {
		return nil, 0, err
	}
	f, err := h.folder(ctx, rd, st, r.PathValue("collection"), false)
	if err != nil {
		return nil, 0, err
	}
	if rd, err = a.Read(ctx, who.Opening{Route: r.Pattern, File: f.File.ID, Query: "collection"}); err != nil {
		return nil, 0, err
	}
	if st, err = rd.State(ctx); err != nil {
		return nil, 0, err
	}
	if f = vec.FolderAt(st, f.Path); !f.Live() {
		return nil, 0, noFile()
	}
	s, err := h.set(ctx, rd, f)
	return s, st.Head, err
}

func (h *Handlers) set(ctx context.Context, rd *who.Reader, f vec.Folder) (*vec.Set, error) {
	s, err := h.known.Ready(ctx, rd.Owner(), f, rd.OpenKept)
	if err != nil {
		return nil, err
	}
	s.Loaded = h.opened
	// So that several callers can search at once.
	s.Width = s.WidthWithin(h.statementMemory() / 4)
	return s, nil
}

// searching finds the collection of the request, takes the memory to read it and more, and runs f. When the
// collection changed meanwhile, its files may be gone: then all of it starts again.
func (h *Handlers) searching(ctx context.Context, r *http.Request, a who.Access, p *place, more func(*vec.Set) int64, f func(*vec.Set, uint64) error) error {
	s, head, err := h.finding(ctx, r, a)
	if err != nil {
		return err
	}
	for round := 1; ; round++ {
		if err = h.take(ctx, p, s.Memory(s.Width)+more(s)); err == nil {
			err = f(s, head)
		}
		if err == nil || round == readRounds || ctx.Err() != nil {
			return err
		}
		p.keep(0)
		now, at, gone := h.finding(ctx, r, a)
		if gone != nil {
			return gone
		}
		if now.Folder.Same(s.Folder) {
			return err
		}
		s, head = now, at
	}
}

func (h *Handlers) listCollections(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	ctx, stop, told := h.timed(r.Context(), 0)
	defer stop()
	out := []any{}
	err = func() error {
		rd, err := a.Read(ctx, who.Opening{Route: r.Pattern, Query: "collection"})
		if err != nil {
			return err
		}
		st, err := rd.State(ctx)
		if err != nil {
			return err
		}
		all := slices.DeleteFunc(vec.Folders(st), func(f vec.Folder) bool { return !f.Live() })
		list, err := h.known.DescribeAll(ctx, rd.Owner(), all, rd.OpenKept)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(list, func(t vec.Told) bool { return unreadable(t.Err) }) {
			// One that went away in this moment is not damaged.
			if st, err = rd.State(ctx); err != nil {
				return err
			}
		}
		for i, t := range list {
			f := all[i]
			switch {
			case t.Err == nil:
				out = append(out, describe(f, t.What))
			case !unreadable(t.Err):
				return t.Err
			case vec.FolderAt(st, f.Path).Live():
				out = append(out, damaged{f.Path, true, len(f.Segments), f.Bytes()})
			}
		}
		return nil
	}()
	if err != nil {
		return told(err)
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"collections": out})
}

func (h *Handlers) getCollection(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	ctx, stop, told := h.timed(r.Context(), 0)
	defer stop()
	var out described
	err = h.searching(ctx, r, a, p, func(*vec.Set) int64 { return 0 }, func(s *vec.Set, _ uint64) error {
		if err := s.Load(ctx); err != nil {
			return err
		}
		n := s.Count()
		out = describe(s.Folder, s.What)
		out.Items = &n
		return nil
	})
	if err != nil {
		return told(err)
	}
	p.keep(0)
	return httpx.JSON(w, http.StatusOK, out)
}

func (h *Handlers) nearest(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	body, err := h.read(w, r, p, maxNearBody, false)
	if err != nil {
		return err
	}
	ctx, stop, told := h.timed(r.Context(), 0)
	defer stop()
	type hit struct {
		ID       string          `json:"id"`
		Distance float64         `json:"distance"`
		Text     *string         `json:"text"`
		Tags     json.RawMessage `json:"tags"`
	}
	out := struct {
		Items  []hit  `json:"items"`
		Commit uint64 `json:"commit"`
	}{Items: []hit{}}
	// The answer is encoded while the memory is still counted: its texts, once more, in JSON.
	more := func(s *vec.Set) int64 { return 2*int64(len(body)) + 2*vec.AnswerNeed(maxNear, s.Width) }
	var asked vectorsOf
	err = h.searching(ctx, r, a, p, more, func(s *vec.Set, head uint64) error {
		q, err := decodeNear(body, s.What)
		if err != nil {
			return err
		}
		if q.vector == nil {
			// Nobody waits for memory while Huginn is asked.
			p.keep(0)
			if err := h.vectors(ctx, &asked, s, embed.Query, []string{q.text}); err != nil {
				return err
			}
			q.vector = asked.list[0]
			if err := h.take(ctx, p, s.Memory(s.Width)+more(s)); err != nil {
				return err
			}
		}
		hits, err := s.Nearest(ctx, q.vector, q.k, q.filter)
		if err != nil {
			return err
		}
		out.Commit, out.Items = head, out.Items[:0]
		for _, x := range hits {
			out.Items = append(out.Items, hit{x.ID, x.Distance, x.Text, x.Tags})
		}
		return nil
	})
	if err != nil {
		return told(err)
	}
	// Of the segments nothing is left; only the answer still takes room.
	p.keep(2 * vec.AnswerNeed(maxNear, 0))
	return httpx.JSON(w, http.StatusOK, out)
}

// vectorsOf are the vectors that a request had made, for a collection of this name and dimension. When the request begins
// again because the collection changed, they are not made and paid for a second time.
type vectorsOf struct {
	name      string
	dimension int
	list      [][]byte
}

// vectors has the texts made into vectors for the collection. Only the name that it was made with gives any that mean
// something in it.
func (h *Handlers) vectors(ctx context.Context, to *vectorsOf, s *vec.Set, tag string, texts []string) error {
	if to.list != nil && to.name == s.What.EmbedName && to.dimension == s.What.Dimension {
		return nil
	}
	// Nothing here is "changed" for good: what cannot be asked with the name of the collection waits for an order to build
	// it anew.
	notReady := func() error {
		h.otherVectors(ctx, s.Space)
		return noVectors("not_ready")
	}
	// A collection that was made with another name than the one of now is read and written with its own, as long as that
	// answers as it did and until it is built anew.
	name := h.Embed.Set()
	old := name != "" && name != s.What.EmbedName
	if old {
		h.otherVectors(ctx, s.Space)
		name = s.What.EmbedName
	}
	got, err := h.Embed.As(ctx, name, tag, texts)
	if errors.Is(err, embed.ErrInput) {
		return errs.New("invalid_request", map[string]any{"field": "text", "reason": "not_taken"})
	}
	if old && (err != nil || got.Dimension != s.What.Dimension) {
		return noVectors("not_ready")
	}
	if err != nil {
		return err
	}
	if got.Name != s.What.EmbedName || got.Dimension != s.What.Dimension {
		return notReady()
	}
	*to = vectorsOf{got.Name, got.Dimension, got.List}
	return nil
}

type near struct {
	vector []byte
	text   string // in the place of the vector
	k      int
	filter vec.Filter
}

func decodeNear(body []byte, c vec.Collection) (near, error) {
	var q near
	said := false
	err := decode(body, map[string]field{"vector": vector(&q.vector, c.Dimension), "k": number(&q.k), "filter": tags(&q.filter),
		"text": func(d *jsontext.Decoder) error { said = true; return text(&q.text)(d) }})
	switch {
	case err != nil:
		return q, err
	case said && (!c.Embed || q.vector != nil || strings.TrimSpace(q.text) == "" || len(q.text) > vec.MaxText):
		return q, httpx.Invalid("text")
	case !said && q.vector == nil:
		return q, httpx.Invalid("vector")
	case q.k < 1 || q.k > maxNear:
		return q, httpx.Invalid("k")
	}
	return q, nil
}

// changing is what a write to a collection begins with: the right to write, a place, and, unless there is no such
// collection, the body of at most most bytes. spent is how much of the time of the request that took, the body apart,
// whose time is the caller's.
func (h *Handlers) changing(w http.ResponseWriter, r *http.Request, most int64) (wr *who.Writer, p *place, body []byte, spent time.Duration, err error) {
	// With a key the collection is not looked for before the body: the handler looks for it after all the same.
	if t := takenBefore(r); t != nil {
		return t.wr, t.p, t.body, t.spent, nil
	}
	a, p, err := h.enter(r)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	began := time.Now()
	// Who removes a collection looks for it at once.
	if wr, err = a.Write(); err == nil && most > 0 && r.PathValue("collection") != "" {
		err = h.exists(r, wr)
	}
	spent = time.Since(began)
	if err == nil && most > 0 {
		body, err = h.read(w, r, p, most, true)
	}
	if err != nil {
		p.end()
		return nil, nil, nil, 0, err
	}
	return wr, p, body, spent, nil
}

// exists says before the body is read that there is no such collection. It is asked again after.
func (h *Handlers) exists(r *http.Request, wr *who.Writer) error {
	ctx, stop, told := h.timed(r.Context(), 0)
	defer stop()
	st, err := wr.State(ctx)
	if err == nil {
		_, err = h.folder(ctx, &wr.Reader, st, r.PathValue("collection"), false)
	}
	return told(err)
}

// idemKey is the header Idempotency-Key, or empty when there is none.
func idemKey(r *http.Request) (string, error) {
	all := r.Header.Values("Idempotency-Key")
	if len(all) == 0 {
		return "", nil
	}
	k := all[0]
	if len(all) > 1 || len(k) < 1 || len(k) > 128 || strings.ContainsFunc(k, func(c rune) bool { return c < '!' || c > '~' }) {
		return "", httpx.Invalid("Idempotency-Key")
	}
	return k, nil
}

// asked is what makes two requests under one key the same.
func asked(r *http.Request, body []byte) string {
	sum := sha256.New()
	_, _ = sum.Write([]byte(r.Pattern + "\n" + r.PathValue("collection") + "\n"))
	_, _ = sum.Write(body)
	return hex.EncodeToString(sum.Sum(nil))
}

// segment is what one request adds to a collection.
type segment struct {
	items []vec.Item
	gone  []string
}

// written is what became of it.
type written struct {
	commit uint64
	count  int
	again  bool // an earlier request with the same key did it, and count is not known
}

// adding is a request that writes one more segment to a collection.
type adding struct {
	key, request string // of the header Idempotency-Key, and what makes a repeat the same
	segments     int    // how many the collection may have before
	// need is the memory for the rest, once the ids of the collection are known.
	need func(*vec.Set) int64
	// read reads the request, and next says what to write, from what the collection holds in this moment.
	read func(*vec.Set) error
	next func(context.Context, *vec.Set) (segment, error)
}

// add does it. When the collection changes before the commit stands, all of it is done again from what it is then.
func (h *Handlers) add(ctx context.Context, r *http.Request, wr *who.Writer, p *place, do adding) (written, error) {
	for range rounds {
		p.keep(0)
		st, err := wr.State(ctx)
		if err != nil {
			return written{}, err
		}
		f, err := h.folder(ctx, &wr.Reader, st, r.PathValue("collection"), false)
		if err != nil {
			return written{}, err
		}
		s, err := h.set(ctx, &wr.Reader, f)
		if err != nil {
			return written{}, err
		}
		out, err := h.addTo(ctx, r, wr, p, s, st.Head, do)
		if err == nil {
			return out, nil
		}
		if errors.Is(err, errChanged) {
			continue
		}
		// A file that went away while it was read is no fault when the collection is another one now.
		now, stateErr := wr.State(ctx)
		if stateErr != nil || !errs.Is(err, "internal_error") || vec.FolderAt(now, f.Path).Same(f) {
			return written{}, err
		}
	}
	return written{}, errs.New("store_unavailable", map[string]any{"reason": "busy"})
}

func (h *Handlers) addTo(ctx context.Context, r *http.Request, wr *who.Writer, p *place, s *vec.Set, head uint64, do adding) (written, error) {
	// The ids first: how many bytes they have decides what the rest needs. Between the two takes nothing is held but
	// their hashes, 16 bytes for each row, so that nobody waits for memory while keeping it from others.
	if err := h.take(ctx, p, s.LoadNeed()); err != nil {
		return written{}, err
	}
	if err := s.Load(ctx); err != nil {
		return written{}, err
	}
	p.keep(0)
	if err := h.take(ctx, p, s.LoadNeed()+do.need(s)); err != nil {
		return written{}, err
	}
	if err := do.read(s); err != nil {
		return written{}, err
	}
	if do.key != "" {
		// Before anything is asked of the collection: a repeat is answered also when there would be no room for it now.
		n, _, done, err := wr.Repeated(ctx, do.key, do.request)
		if err != nil || done {
			return written{commit: n, again: done}, err
		}
	}
	g, err := do.next(ctx, s)
	if err != nil {
		return written{}, err
	}
	out := written{commit: head, count: len(g.items) + len(g.gone)}
	if out.count == 0 && do.key == "" {
		return out, nil
	}
	parts := []segment{g}
	var marks int64 // how large the segments are at most that only say what is gone
	if out.count == 0 {
		// Nothing matched, and a repeat is not to look again: its key needs a commit, and a commit needs a change. This
		// is a segment without a row, which the next merge takes away. It touches no file that others write.
		marks = vec.Most(0, 0, 0, 0)
	} else if len(g.items) == 0 {
		if parts, marks, err = h.marks(p, g.gone, wr.FileBytes()); err != nil {
			return written{}, err
		}
	}
	if len(s.Folder.Segments)+len(parts) > do.segments {
		return written{}, errs.New("segments_full", map[string]any{"max": do.segments})
	}
	var changes []space.Change
	for i, part := range parts {
		file, err := vec.Build(ctx, part.items, part.gone)
		if err != nil {
			return written{}, err
		}
		defer file.Close()
		changes = append(changes, space.Change{Op: domain.OpPut, Path: s.Path(i, len(part.items), len(part.gone)),
			Kind: domain.KindVectors, Body: file.Reader(), Size: file.Size()})
	}
	opts := []space.Option{space.TakingAway(marks), space.InCollections, space.While(func(st *domain.State) error {
		if now := vec.FolderAt(st, s.Folder.Path); !now.Live() || !now.Same(s.Folder) {
			return errChanged
		}
		return nil
	})}
	if do.key != "" {
		opts = append(opts, space.IdempotentAs(do.key, do.request))
	}
	// The commit ends with the request alone: a time that is over in the middle of it would leave open what it did.
	out.commit, _, err = wr.Commit(r.Context(), changes, opts...)
	return out, err
}

// marks shares the ids that a deletion found out among segments that a file can hold, all for one commit. When it is
// more than one commit or the memory takes, nothing is deleted: fewer at a time go. bytes is the most that they take.
func (h *Handlers) marks(p *place, gone []string, fileBytes int64) (parts []segment, bytes int64, err error) {
	var ids int64
	for _, list := range vec.Split(gone, min(maxMarks, fileBytes)) {
		var n int64
		for _, id := range list {
			n += int64(len(id))
		}
		ids += n
		bytes += vec.Most(0, 0, len(list), n)
		parts = append(parts, segment{gone: list})
	}
	need := ids + sqlbox.FillNeed(bytes)
	if need > h.statementBound(p) {
		// As for a search: more than the container can give to one request.
		return nil, 0, errNeverFits()
	}
	if len(parts) > domain.MaxChanges || need > h.statementMemory() {
		return nil, 0, errs.New("invalid_request", map[string]any{"field": "filter", "reason": "too_many"})
	}
	return parts, bytes, nil
}

func full(reason string, most int) error {
	return errs.New("space_full", map[string]any{"reason": reason, "max": most})
}

// uploadNeed is the most memory that the items of a body of size bytes take, decoded and in their segment. A number is
// at least two characters of the body and four bytes of a vector; everything else is no longer than it was written.
func uploadNeed(size int) int64 {
	decoded := 2 * int64(size)
	return decoded + maxItems*512 + sqlbox.FillNeed(vec.Most(maxItems, decoded, 0, 0))
}

func (h *Handlers) putItems(w http.ResponseWriter, r *http.Request) error {
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	wr, p, body, spent, err := h.changing(w, r, maxUpload)
	if err != nil {
		return err
	}
	defer p.end()
	ctx, stop, told := h.timed(r.Context(), spent)
	defer stop()
	need := func(s *vec.Set) int64 {
		if s.What.Embed {
			// The vectors are not in the body: once as they come, and once in the segment.
			return uploadNeed(len(body)) + 3*maxItems*4*int64(s.What.Dimension)
		}
		return uploadNeed(len(body))
	}
	var list []vec.Item
	var made vectorsOf
	read := func(s *vec.Set) error {
		list = nil
		err := decode(body, map[string]field{"items": itemList(&list, s.What.Dimension, s.What.Embed)})
		if err == nil && len(list) == 0 {
			err = httpx.Invalid("items")
		}
		return err
	}
	next := func(ctx context.Context, s *vec.Set) (segment, error) {
		names := make([]string, len(list))
		for i, it := range list {
			names[i] = it.ID
		}
		fresh := 0
		for _, there := range s.There(names) {
			if !there {
				fresh++
			}
		}
		// Items that are replaced can be written also when a lower limit is set than there are items.
		if most := h.MaxItems(); fresh > 0 && int64(s.Count()+fresh) > most {
			return segment{}, full("collection", int(most))
		}
		if s.What.Embed {
			texts := make([]string, len(list))
			for i, it := range list {
				texts[i] = *it.Text
			}
			if err := h.vectors(ctx, &made, s, embed.Collection, texts); err != nil {
				return segment{}, err
			}
			for i := range list {
				list[i].Vector = made.list[i]
			}
		}
		return segment{items: list}, nil
	}
	out, err := h.add(ctx, r, wr, p, adding{key, asked(r, body), cmp.Or(h.maxSegments, maxSegments), need, read, next})
	if err != nil {
		return told(err)
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"commit": out.commit, "items": len(list)})
}

func (h *Handlers) deleteItems(w http.ResponseWriter, r *http.Request) error {
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	wr, p, body, spent, err := h.changing(w, r, maxDeleteBody)
	if err != nil {
		return err
	}
	defer p.end()
	ctx, stop, told := h.timed(r.Context(), spent)
	defer stop()
	var names []string
	var filter vec.Filter
	err = decode(body, map[string]field{"filter": tags(&filter), "ids": func(d *jsontext.Decoder) error {
		names = []string{}
		return array(d, maxItems, func(d *jsontext.Decoder) error {
			name := ""
			err := itemID(&name)(d)
			names = append(names, name)
			return err
		})
	}})
	switch {
	case err != nil:
		return err
	case len(names) > 0 && filter != nil:
		return httpx.Invalid("filter")
	case len(names) == 0 && filter == nil:
		return httpx.Invalid("ids")
	case names != nil && len(names) == 0, filter != nil && len(filter) == 0:
		// An empty filter would mean everything: who wants that deletes the collection.
		return httpx.Invalid("filter")
	}
	slices.Sort(names)
	names = slices.Compact(names)
	need := func(s *vec.Set) int64 {
		if filter == nil {
			return sqlbox.FillNeed(vec.Most(0, 0, len(names), int64(len(body))))
		}
		found, ids := s.MatchingNeed()
		// The segments are read before the new ones are made, each of which begins with some empty pages.
		return found + max(s.Memory(s.Width), sqlbox.FillNeed(domain.MaxChanges*vec.Most(0, 0, 0, 0)+vec.Most(0, 0, s.Folder.Rows(), ids)))
	}
	next := func(ctx context.Context, s *vec.Set) (segment, error) {
		if filter != nil {
			found, err := s.Matching(ctx, filter)
			return segment{gone: found}, err
		}
		var gone []string
		for i, there := range s.There(names) {
			if there {
				gone = append(gone, names[i])
			}
		}
		return segment{gone: gone}, nil
	}
	out, err := h.add(ctx, r, wr, p, adding{key: key, request: asked(r, body), segments: cmp.Or(h.maxSegments, maxSegments) + moreMarks, need: need,
		read: func(*vec.Set) error { return nil }, next: next})
	if errs.Is(err, "segments_full") {
		// A merge makes room by itself, so this is no answer to keep for the key.
		err = errs.New("store_unavailable", map[string]any{"reason": "segments_full"})
	}
	if err != nil {
		return told(err)
	}
	if out.again {
		return httpx.JSON(w, http.StatusOK, map[string]any{"commit": out.commit, "deleted": nil})
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"commit": out.commit, "deleted": out.count})
}

func (h *Handlers) createCollection(w http.ResponseWriter, r *http.Request) error {
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	wr, p, body, spent, err := h.changing(w, r, maxDescribeBody)
	if err != nil {
		return err
	}
	defer p.end()
	ctx, stop, told := h.timed(r.Context(), spent)
	defer stop()
	path, distance, dimension, embeds := "", "", 0, false
	sized := false
	if err := decode(body, map[string]field{"path": text(&path), "distance": text(&distance), "embed": truth(&embeds),
		"dimension": func(d *jsontext.Decoder) error { sized = true; return number(&dimension)(d) }}); err != nil {
		return err
	}
	switch {
	case path == "":
		return httpx.Invalid("path")
	case embeds && sized:
		return httpx.Invalid("dimension")
	case distance != "" && !slices.Contains(domain.Distances(), distance):
		return httpx.Invalid("distance")
	case !embeds && (dimension < 1 || dimension > domain.MaxDimension):
		return httpx.Invalid("dimension")
	}
	if err := domain.CheckCollection(path); err != nil {
		return err
	}
	name := ""
	if embeds {
		if name, dimension, err = h.Embed.Learn(ctx); err != nil {
			return told(err)
		}
	}
	c := vec.New(dimension, distance, h.Gate.Clock.Now())
	if embeds {
		c = c.Embedding(name)
	}
	out, err := h.make(ctx, r, wr, key, asked(r, body), path, c)
	if err != nil {
		return told(err)
	}
	return httpx.JSON(w, http.StatusCreated, out)
}

func truth(to *bool) field {
	return func(d *jsontext.Decoder) error {
		if k := d.PeekKind(); k != 't' && k != 'f' {
			return errKind
		}
		t, err := d.ReadToken()
		if err == nil {
			*to = t.Bool()
		}
		return err
	}
}

// make writes the description of a new collection. What an earlier one at the place left is removed first.
func (h *Handlers) make(ctx context.Context, r *http.Request, wr *who.Writer, key, request, path string, c vec.Collection) (described, error) {
	b, err := c.Encode()
	if err != nil {
		return described{}, err
	}
	most := cmp.Or(h.maxCollections, maxCollections)
	// rest is what is left there of an earlier collection. The names of files do not differ by capitals alone.
	rest := func(st *domain.State) (left []vec.Folder, count int) {
		for _, f := range vec.Folders(st) {
			if f.Live() {
				count++
			} else if strings.EqualFold(f.Path, path) {
				left = append(left, f)
			}
		}
		return left, count
	}
	opts := []space.Option{space.InCollections, space.While(func(st *domain.State) error {
		left, count := rest(st)
		if len(left) > 0 {
			return errChanged
		}
		// A place that is taken is told as such, also when there is no room for more.
		if count >= most && st.At(vec.DescriptionPath(path)) == nil {
			return full("collections", most)
		}
		return nil
	})}
	if key != "" {
		opts = append(opts, space.IdempotentAs(key, request))
	}
	for range rounds {
		st, err := wr.State(ctx)
		if err != nil {
			return described{}, err
		}
		left, _ := rest(st)
		for _, f := range left {
			if _, err := h.clear(ctx, r, wr, f); err != nil && !errors.Is(err, errChanged) {
				return described{}, err
			}
		}
		_, results, err := wr.Commit(r.Context(), []space.Change{{Op: domain.OpPut, Path: vec.DescriptionPath(path), Kind: domain.KindVectors,
			MediaType: "application/json", Body: bytes.NewReader(b), Size: int64(len(b))}}, opts...)
		if errors.Is(err, errChanged) {
			continue
		}
		if err != nil {
			return described{}, err
		}
		return h.made(ctx, wr, results[0].File)
	}
	return described{}, errs.New("store_unavailable", map[string]any{"reason": "busy"})
}

// made shows a collection as it was when it was made: a repeat of the request gets the answer of the first.
func (h *Handlers) made(ctx context.Context, wr *who.Writer, file string) (described, error) {
	st, err := wr.State(ctx)
	if err != nil {
		return described{}, err
	}
	f := st.Files[file]
	if f == nil || f.DeletedAt != nil {
		return described{}, noFile() // it was removed since
	}
	folder := vec.Folder{Path: domain.CollectionOf(f.Path), File: f}
	c, err := h.known.Describe(ctx, wr.Owner(), folder, wr.OpenKept)
	if err != nil {
		return described{}, err
	}
	out, none := describe(folder, c), 0
	out.Items = &none
	return out, nil
}

func (h *Handlers) deleteCollection(w http.ResponseWriter, r *http.Request) error {
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	wr, p, _, spent, err := h.changing(w, r, 0)
	if err != nil {
		return err
	}
	defer p.end()
	ctx, stop, told := h.timed(r.Context(), spent)
	defer stop()
	for range rounds {
		st, err := wr.State(ctx)
		if err != nil {
			return told(err)
		}
		var before uint64
		done := false
		var opts []space.Option
		if key != "" {
			// Asked after the state was read: a repeat that finds the collection gone by the first request finds its key too.
			request := asked(r, nil)
			var results []domain.Result
			if before, results, done, err = wr.Repeated(ctx, key, request); err != nil {
				return told(err)
			}
			if done {
				var purged []string
				for _, one := range results {
					purged = append(purged, one.File) // one that is still there is left alone
				}
				removeObjects(ctx, wr, purged)
			} else {
				opts = append(opts, space.IdempotentAs(key, request))
			}
		}
		f, err := h.folder(ctx, &wr.Reader, st, r.PathValue("collection"), true)
		if done && (errs.Is(err, "file_not_found") || err == nil && f.Live()) {
			// It is gone. One that lives at the same path was made since, and is not what this request was about.
			return httpx.JSON(w, http.StatusOK, map[string]any{"commit": before})
		}
		if err != nil {
			return told(err)
		}
		n, err := h.clear(ctx, r, wr, f, opts...)
		if errors.Is(err, errChanged) {
			continue
		}
		if err != nil {
			return told(err)
		}
		return httpx.JSON(w, http.StatusOK, map[string]any{"commit": n})
	}
	return errs.New("store_unavailable", map[string]any{"reason": "busy"})
}

// removeObjects removes the objects of files that a commit purged.
func removeObjects(ctx context.Context, wr *who.Writer, purged []string) {
	if err := wr.Forget(ctx, purged); err != nil {
		// The files are gone from the space. Their objects go with the next look for what nothing names.
		logx.Event(ctx, "muninn.collection.objects_left", logx.Count(len(purged)))
	}
}

// clear removes a collection, or what is left of one. One commit holds 100 changes. When there are more files, the
// first commit puts the description into the trash, and from then on nobody finds the collection, whatever happens to
// the commits after it. The description itself goes with the last one: until then it says whose files these are.
// The options, which hold the key of the request, are for the first commit.
func (h *Handlers) clear(ctx context.Context, r *http.Request, wr *who.Writer, f vec.Folder, opts ...space.Option) (uint64, error) {
	for {
		files := f.Files()
		if f.File != nil {
			files = append(files[1:], f.File)
		}
		var changes []space.Change
		var purged []string
		last := len(files) <= domain.MaxChanges
		if !last {
			if f.Live() {
				changes = append(changes, space.Change{Op: domain.OpDelete, FileID: f.File.ID, Base: f.File.Newest()})
			}
			files = files[:domain.MaxChanges-len(changes)]
		}
		for _, file := range files {
			changes = append(changes, space.Change{Op: domain.OpPurge, FileID: file.ID, Base: file.Newest()})
			purged = append(purged, file.ID)
		}
		n, _, err := wr.Commit(r.Context(), changes, append(opts, space.InCollections, space.While(func(st *domain.State) error {
			if !vec.FolderAt(st, f.Path).Same(f) {
				return errChanged
			}
			return nil
		}))...)
		if err != nil {
			return 0, err
		}
		opts = nil
		removeObjects(r.Context(), wr, purged)
		if last {
			return n, nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		st, err := wr.State(ctx)
		if err != nil {
			return 0, err
		}
		f = vec.FolderAt(st, f.Path)
	}
}
