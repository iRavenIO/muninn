package data

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/notes"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
)

// The memory: each item is a note, so all that is true of a file is true of it. An item is
// found by its id through the state.

const (
	memoryFolder = "memory/"
	usualKind    = "fact"

	maxMemory     = 16_000 // characters of the text
	maxMemoryBody = 256 << 10
	maxSubject    = 200 // characters
	maxSource     = 250 // characters: a value of the front matter has at most 1,000 bytes
	maxMemoryTags = 32
	// opening is how many notes of a recall are read at once.
	opening = 8
)

var (
	kindForm = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	tagForm  = regexp.MustCompile(`^[\pL\pN][\pL\pN\pM_/-]{0,63}$`)
)

// item is one item of the memory in an answer.
type memoryItem struct {
	ID      string   `json:"id"`
	At      string   `json:"at"`
	Author  string   `json:"author"`
	Kind    string   `json:"kind"`
	Subject *string  `json:"subject"`
	Tags    []string `json:"tags"`
	Source  *string  `json:"source"`
	Expires *string  `json:"expires"`
	Text    *string  `json:"text,omitempty"`
	Version int      `json:"version"`
	Score   *float64 `json:"score,omitempty"`

	file *domain.File
	at   time.Time
}

// remembered reads a file as an item of the memory. The file says its id in its name and in its front matter. The author
// and the time are those of its first version, which a writer of the file cannot say otherwise. A version that was
// dropped stays in the list, so both stay known.
func remembered(f *domain.File) (memoryItem, bool) {
	id := f.Front["id"]
	if f.Kind != domain.KindNote || !strings.HasPrefix(f.Path, memoryFolder) || !ids.Valid(id, domain.MemoryPrefix) || path.Base(f.Path) != id+".md" {
		return memoryItem{}, false
	}
	first := f.Versions[0]
	optional := func(k string) *string {
		if v := f.Front[k]; v != "" {
			return &v
		}
		return nil
	}
	out := memoryItem{ID: id, Author: first.Author, Kind: f.Front["kind"], Subject: optional("subject"), Tags: append([]string{}, f.Tags...),
		Source: optional("source"), Expires: optional("expires"), Version: f.Newest(), file: f, at: first.At}
	if !kindForm.MatchString(out.Kind) {
		out.Kind = usualKind
	}
	out.At = out.at.UTC().Format(domain.TimeForm)
	return out, true
}

// over says whether the item has expired.
func (m memoryItem) over(now time.Time) bool {
	if m.Expires == nil {
		return false
	}
	at, err := time.Parse(time.RFC3339, *m.Expires)
	return err == nil && !at.After(now)
}

// memoriesIn are the items of a space by their ids. Of two files that say one id the one that was there first is it.
func memoriesIn(st *domain.State) map[string]memoryItem {
	out := map[string]memoryItem{}
	for _, f := range st.Files {
		if m, ok := remembered(f); ok && f.DeletedAt == nil {
			if was, twice := out[m.ID]; !twice || f.Versions[0].Commit < was.file.Versions[0].Commit {
				out[m.ID] = m
			}
		}
	}
	return out
}

func newestFirst(a, b memoryItem) int { return cmp.Or(b.at.Compare(a.at), cmp.Compare(b.ID, a.ID)) }

// asked is what a request says of an item. A field left nil was not said.
type memoryFields struct {
	text, kind, subject, source, expires *string
	tags                                 []string
}

func optionalText(to **string) field {
	return func(d *jsontext.Decoder) error {
		s := ""
		if err := text(&s)(d); err != nil {
			return err
		}
		*to = &s
		return nil
	}
}

func (m *memoryFields) check() error {
	line := func(s *string, most int) bool {
		return s == nil || utf8.RuneCountInString(*s) <= most && !strings.ContainsFunc(*s, unicode.IsControl)
	}
	switch {
	case m.text != nil && (strings.TrimSpace(*m.text) == "" || utf8.RuneCountInString(*m.text) > maxMemory):
		return httpx.Invalid("text")
	case m.kind != nil && !kindForm.MatchString(*m.kind):
		return httpx.Invalid("kind")
	case !line(m.subject, maxSubject):
		return httpx.Invalid("subject")
	case !line(m.source, maxSource):
		return httpx.Invalid("source")
	}
	if m.expires != nil && *m.expires != "" {
		at, err := time.Parse(time.RFC3339, *m.expires)
		if err != nil || at.Year() < 1 || at.Year() > 9999 {
			return httpx.Invalid("expires")
		}
		s := at.UTC().Format(domain.TimeForm)
		m.expires = &s
	}
	return nil
}

// front is what stands at the top of the note for what is said, each with its line. An empty value takes the line away.
// What a caller wrote is quoted, so that it cannot begin a line of its own.
func (m *memoryFields) front() (out [][2]string) {
	add := func(key string, v *string, quoted bool) {
		if v == nil {
			return
		}
		s := *v
		if quoted && s != "" {
			s = strconv.Quote(s)
		}
		out = append(out, [2]string{key, s})
	}
	add("kind", m.kind, false)
	add("subject", m.subject, true)
	if m.tags != nil {
		tags := ""
		if len(m.tags) > 0 {
			tags = "[" + strings.Join(m.tags, ", ") + "]"
		}
		add("tags", &tags, false)
	}
	add("source", m.source, true)
	add("expires", m.expires, false)
	return out
}

func (h *Handlers) remember(w http.ResponseWriter, r *http.Request) error {
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	wr, p, body, err := h.remembering(w, r)
	if err != nil {
		return err
	}
	defer p.end()
	var m memoryFields
	if err := decode(body, map[string]field{"text": optionalText(&m.text), "kind": optionalText(&m.kind), "subject": optionalText(&m.subject),
		"tags": texts(&m.tags, maxMemoryTags, tagForm.MatchString), "source": optionalText(&m.source), "expires": optionalText(&m.expires)}); err != nil {
		return err
	}
	if m.text == nil {
		return httpx.Invalid("text")
	}
	if err := m.check(); err != nil {
		return err
	}
	if m.kind == nil {
		kind := usualKind
		m.kind = &kind
	}
	ctx := r.Context()
	var opts []space.Option
	if key != "" {
		request := asked(r, body)
		_, results, done, err := wr.Repeated(ctx, key, request)
		if err != nil {
			return err
		}
		if done {
			return h.itemAnswer(w, r, wr, results[0], http.StatusCreated)
		}
		opts = append(opts, space.IdempotentAs(key, request))
	}
	now, id := h.Gate.Clock.Now().UTC(), ids.New(domain.MemoryPrefix)
	lines := append([][2]string{{"id", id}, {"at", now.Format(domain.TimeForm)}, {"author", wr.Author()}}, m.front()...)
	note := changeFront("---\n---\n", lines) + *m.text
	_, results, err := wr.Commit(ctx, []space.Change{{Op: domain.OpPut, Path: memoryFolder + now.Format("2006/01/") + id + ".md", Kind: domain.KindNote,
		MediaType: "text/markdown", Body: strings.NewReader(note), Size: int64(len(note))}}, opts...)
	if err != nil {
		return err
	}
	return h.itemAnswer(w, r, wr, results[0], http.StatusCreated)
}

// remembering is what a write to the memory begins with: the right to write, a place, and the body.
func (h *Handlers) remembering(w http.ResponseWriter, r *http.Request) (wr *who.Writer, p *place, body []byte, err error) {
	a, p, err := h.enter(r)
	if err != nil {
		return nil, nil, nil, err
	}
	if wr, err = a.Write(); err == nil {
		body, err = h.read(w, r, p, maxMemoryBody, false)
	}
	if err != nil {
		p.end()
		return nil, nil, nil, err
	}
	return wr, p, body, nil
}

// changeFront sets lines of the front matter of a note and leaves the rest of it as it is.
func changeFront(head string, set [][2]string) string {
	lines := strings.SplitAfter(strings.TrimSuffix(head, "\n"), "\n")
	open, end := lines[0], lines[len(lines)-1]+"\n"
	lines = lines[1 : len(lines)-1]
	for _, kv := range set {
		var out []string
		under, put := false, kv[1] == ""
		for _, l := range lines {
			nested := under && (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t") || strings.HasPrefix(l, "- ") || strings.TrimSpace(l) == "-")
			if nested {
				continue
			}
			if under = strings.HasPrefix(l, kv[0]+":"); !under {
				out = append(out, l)
			} else if !put {
				out, put = append(out, kv[0]+": "+kv[1]+"\n"), true
			}
		}
		if !put {
			out = append(out, kv[0]+": "+kv[1]+"\n")
		}
		lines = out
	}
	return open + strings.Join(lines, "") + end
}

// readItem gives the front matter and the text of the newest version of an item.
func readItem(ctx context.Context, rd *who.Reader, f *domain.File) (head, body string, err error) {
	from, _, err := rd.Open(ctx, f.ID, f.Newest())
	if err != nil {
		return "", "", err
	}
	defer func() { _ = from.Close() }()
	b, err := io.ReadAll(io.LimitReader(from, notes.MaxNote+1))
	if err != nil {
		return "", "", err
	}
	if len(b) > notes.MaxNote {
		return "", "", errs.New("file_too_large")
	}
	note := string(b)
	body = search.Body(note)
	return note[:len(note)-len(body)], body, nil
}

// itemAnswer shows the item that a write made or changed, as the space has it now.
func (h *Handlers) itemAnswer(w http.ResponseWriter, r *http.Request, wr *who.Writer, made domain.Result, status int) error {
	st, err := wr.State(r.Context())
	if err != nil {
		return err
	}
	f := st.Files[made.File]
	if f == nil || f.DeletedAt != nil {
		return noFile() // it was forgotten since
	}
	m, ok := remembered(f)
	if !ok {
		return noFile()
	}
	_, text, err := readItem(r.Context(), &wr.Reader, f)
	if err != nil {
		return err
	}
	m.Text = &text
	return httpx.JSON(w, status, m)
}

func (h *Handlers) memory(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	ctx := r.Context()
	// For a member it is two openings: one to learn which file the id is, and one of that file.
	rd, err := a.Read(ctx, who.Opening{Route: r.Pattern})
	if err != nil {
		return err
	}
	st, err := rd.State(ctx)
	if err != nil {
		return err
	}
	m, ok := memoriesIn(st)[r.PathValue("id")]
	if !ok {
		return noFile()
	}
	if m, err = h.itemOf(ctx, r, a, m); err != nil {
		return err
	}
	return httpx.JSON(w, http.StatusOK, m)
}

// itemOf reads an item whole, as an opening of its file.
func (h *Handlers) itemOf(ctx context.Context, r *http.Request, a who.Access, m memoryItem) (memoryItem, error) {
	rd, err := a.Read(ctx, who.Opening{Route: r.Pattern, File: m.file.ID})
	if err != nil {
		return m, err
	}
	_, text, err := readItem(ctx, rd, m.file)
	m.Text = &text
	return m, err
}

func (h *Handlers) changeMemory(w http.ResponseWriter, r *http.Request) error {
	wr, p, body, err := h.remembering(w, r)
	if err != nil {
		return err
	}
	defer p.end()
	var m memoryFields
	base := 0
	if err := decode(body, map[string]field{"text": optionalText(&m.text), "kind": optionalText(&m.kind), "subject": optionalText(&m.subject),
		"tags": texts(&m.tags, maxMemoryTags, tagForm.MatchString), "expires": optionalText(&m.expires), "base": number(&base)}); err != nil {
		return err
	}
	if err := m.check(); err != nil {
		return err
	}
	if base < 1 || m.text == nil && len(m.front()) == 0 {
		return httpx.Invalid("base")
	}
	ctx := r.Context()
	st, err := wr.State(ctx)
	if err != nil {
		return err
	}
	was, ok := memoriesIn(st)[r.PathValue("id")]
	if !ok {
		return noFile()
	}
	if was.Version != base {
		return errs.New("version_conflict", map[string]any{"version": was.Version})
	}
	head, text, err := readItem(ctx, &wr.Reader, was.file)
	if err != nil {
		return err
	}
	if m.text != nil {
		text = *m.text
	}
	note := changeFront(head, m.front()) + text
	_, results, err := wr.Commit(ctx, []space.Change{{Op: domain.OpPut, FileID: was.file.ID, Path: was.file.Path, Base: base,
		Body: strings.NewReader(note), Size: int64(len(note))}})
	if err != nil {
		return err
	}
	return h.itemAnswer(w, r, wr, results[0], http.StatusOK)
}

// forgetting is what forget begins with: it takes no body, unless one was taken for an Idempotency-Key.
func (h *Handlers) forgetting(r *http.Request) (wr *who.Writer, p *place, err error) {
	if t := takenBefore(r); t != nil {
		return t.wr, t.p, nil
	}
	a, p, err := h.enter(r)
	if err != nil {
		return nil, nil, err
	}
	if wr, err = a.Write(); err != nil {
		p.end()
	}
	return wr, p, err
}

// forget purges an item with all its versions, and every other file that says it is that item, those in the trash too.
func (h *Handlers) forget(w http.ResponseWriter, r *http.Request) error {
	key, err := idemKey(r)
	if err != nil {
		return err
	}
	wr, p, err := h.forgetting(r)
	if err != nil {
		return err
	}
	defer p.end()
	ctx := r.Context()
	for try := 0; ; try++ {
		st, err := wr.State(ctx)
		if err != nil {
			return err
		}
		var opts []space.Option
		if key != "" {
			// Asked after the state was read: a repeat that finds the item gone by the first request finds its key too.
			request := asked(r, []byte(r.PathValue("id")))
			_, results, done, err := wr.Repeated(ctx, key, request)
			if err != nil {
				return err
			}
			if done {
				var files []string
				for _, one := range results {
					files = append(files, one.File)
				}
				return forgotten(ctx, w, wr, files)
			}
			opts = append(opts, space.IdempotentAs(key, request))
		}
		var changes []space.Change
		var files []string
		for _, f := range st.Files {
			if m, ok := remembered(f); ok && m.ID == r.PathValue("id") && len(changes) < domain.MaxChanges {
				changes, files = append(changes, space.Change{Op: domain.OpPurge, FileID: f.ID, Base: f.Newest()}), append(files, f.ID)
			}
		}
		if len(changes) == 0 {
			return noFile()
		}
		_, _, err = wr.Commit(ctx, changes, opts...)
		if errs.Is(err, "version_conflict") {
			if try < rounds {
				continue
			}
			err = busy() // a repeat may do it, so this is no answer to keep
		}
		if err != nil {
			return err
		}
		return forgotten(ctx, w, wr, files)
	}
}

// forgotten removes the objects of the files that a commit purged, and answers.
func forgotten(ctx context.Context, w http.ResponseWriter, wr *who.Writer, files []string) error {
	if err := wr.Forget(ctx, files); err != nil {
		// The item is gone from the space. Its objects go with the next look for what nothing names.
		logx.Event(ctx, "muninn.memory.objects_left", logx.Count(len(files)))
	}
	return httpx.NoContent(w)
}

func (h *Handlers) memories(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	q := r.URL.Query()
	page, err := httpx.ReadPage(r)
	if err != nil {
		return err
	}
	kind, subject := q.Get("kind"), q.Get("subject")
	if kind != "" && !kindForm.MatchString(kind) {
		return httpx.Invalid("kind")
	}
	var after struct {
		At time.Time `json:"at"`
		ID string    `json:"id"`
	}
	if v := q.Get("after"); v != "" {
		if err := httpx.DecodeCursor(v, &after); err != nil {
			return err
		}
	}
	rd, err := a.Read(r.Context(), who.Opening{Route: r.Pattern})
	if err != nil {
		return err
	}
	st, err := rd.State(r.Context())
	if err != nil {
		return err
	}
	out := []memoryItem{}
	for _, m := range memoriesIn(st) {
		if (kind == "" || m.Kind == kind) && (subject == "" || m.Subject != nil && *m.Subject == subject) &&
			(after.ID == "" || newestFirst(m, memoryItem{ID: after.ID, at: after.At}) > 0) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, newestFirst)
	var next *string
	if len(out) > page.Limit {
		out = out[:page.Limit]
		last := out[len(out)-1]
		after.At, after.ID = last.at, last.ID
		c := httpx.EncodeCursor(after)
		next = &c
	}
	return httpx.JSON(w, http.StatusOK, map[string]any{"items": out, "next_after": next})
}

func (h *Handlers) recall(w http.ResponseWriter, r *http.Request) error {
	a, p, err := h.enter(r)
	if err != nil {
		return err
	}
	defer p.end()
	body, err := h.read(w, r, p, maxDescribeBody, false)
	if err != nil {
		return err
	}
	q, since, k := "", "", usualHits
	var subject *string
	var kinds, tags []string
	if err := decode(body, map[string]field{"q": text(&q), "k": number(&k), "kinds": texts(&kinds, 32, kindForm.MatchString),
		"subject": optionalText(&subject), "tags": texts(&tags, maxAskedTags, aTag), "since": text(&since)}); err != nil {
		return err
	}
	if err := question(q); err != nil {
		return err
	}
	if err := hitsAsked(k); err != nil {
		return err
	}
	var from time.Time
	if since != "" {
		if from, err = time.Parse(time.RFC3339, since); err != nil {
			return httpx.Invalid("since")
		}
	}
	ctx, stop, told := h.timed(r.Context(), 0)
	defer stop()
	now := h.Gate.Clock.Now()
	// The front matter decides before the best are taken, so that what is left out takes no place from the others.
	// Of two files that say one id, the one that GET answers is the item and the other is nothing.
	var there map[string]memoryItem
	got, err := h.find(ctx, r, a, p, &looking{q: q, mode: modeHybrid, of: func(st *domain.State) { there = memoriesIn(st) }, keep: func(f *domain.File) bool {
		m, ok := there[f.Front["id"]]
		return ok && m.file.ID == f.ID && !m.over(now) && !m.at.Before(from) && (len(kinds) == 0 || slices.Contains(kinds, m.Kind)) &&
			(subject == nil || m.Subject != nil && *m.Subject == *subject) && tagged(f, tags)
	}})
	if err != nil {
		return told(err)
	}
	p.keep(0)
	// An item has the score of its best piece.
	var items []memoryItem
	seen := map[string]bool{}
	for _, x := range got.hits {
		m, _ := remembered(got.files[x.File])
		if !seen[m.ID] {
			seen[m.ID] = true
			m.Score = &x.Score
			items = append(items, m)
		}
	}
	slices.SortStableFunc(items, func(a, b memoryItem) int { return cmp.Or(cmp.Compare(*b.Score, *a.Score), newestFirst(a, b)) })
	items = items[:min(k, len(items))]
	read, failed := make([]*memoryItem, len(items)), make([]error, len(items))
	var all sync.WaitGroup
	turn := make(chan struct{}, opening)
	for i, m := range items {
		all.Go(func() {
			turn <- struct{}{}
			defer func() { <-turn }()
			whole, err := h.itemOf(ctx, r, a, m)
			switch {
			case err == nil:
				read[i] = &whole
			case !errs.Is(err, "file_not_found"): // else it was forgotten in this moment
				failed[i] = err
			}
		})
	}
	all.Wait()
	out := []memoryItem{}
	for i, m := range read {
		if failed[i] != nil {
			return told(failed[i])
		}
		if m != nil {
			out = append(out, *m)
		}
	}
	return httpx.JSON(w, http.StatusOK, got.told(map[string]any{"items": out, "commit": got.commit, "meaning": got.meaning}))
}
