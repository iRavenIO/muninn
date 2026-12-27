package store

import (
	"context"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
)

const (
	// maxWaits and maxExports are how many requests of one caller this copy keeps waiting, and sends an archive to.
	maxWaits   = 8
	maxExports = 2
	// longestWait is the most seconds a request waits for a change.
	longestWait = 60
	// A waiting request looks at the cache every lookEvery. Without a hint there it looks at the store every listEvery.
	lookEvery = 500 * time.Millisecond
	listEvery = 5 * time.Second
)

// perCaller counts what each caller has under way in this copy.
type perCaller struct {
	mu sync.Mutex
	n  map[string]int
}

// take counts one more for the caller of the request, and gives what counts it off again; over most it refuses.
func (p *perCaller) take(ctx context.Context, most int) (func(), error) {
	c := credential.From(ctx)
	id := c.Key
	if id == "" {
		id = c.User
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n[id] >= most {
		return nil, errs.New("rate_limited", map[string]any{"retry_after": int(listEvery / time.Second), "max": most})
	}
	if p.n == nil {
		p.n = map[string]int{}
	}
	p.n[id]++
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.n[id]--; p.n[id] <= 0 {
			delete(p.n, id)
		}
	}, nil
}

func (p *perCaller) total() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, v := range p.n {
		n += v
	}
	return n
}

// described is what a file was after a change, as far as its state still tells it.
type described struct {
	Path      string   `json:"path"`
	Kind      string   `json:"kind"`
	MediaType string   `json:"media_type"`
	Version   int      `json:"version"`
	Size      int64    `json:"size"`
	SHA256    string   `json:"sha256"`
	ChangedAt string   `json:"changed_at"`
	ChangedBy string   `json:"changed_by"`
	Tags      []string `json:"tags"`
}

// change is one change of a commit as a reader is told it. It names no object.
type change struct {
	Op   string `json:"op"`
	File string `json:"file,omitempty"`
	*described
	Versions []int               `json:"versions,omitempty"`
	Template *domain.TemplateRef `json:"template,omitempty"`
}

type commit struct {
	Number  uint64   `json:"number"`
	At      string   `json:"at"`
	Author  string   `json:"author"`
	Changes []change `json:"changes"`
}

// describe says what the file of a put, a move or a restore was after the commit. Of a file that is purged since,
// nothing is said: a reader meets the purge later.
func describe(st *domain.State, c domain.Commit, e domain.Entry) *described {
	f := st.Files[e.File]
	if f == nil {
		return nil
	}
	var d described
	switch e.Op {
	case domain.OpPut:
		return &described{e.Path, e.Kind, e.MediaType, e.Version, e.Size, e.SHA256, c.At, c.Author,
			append([]string{}, e.Tags...)}
	case domain.OpMove:
		d.Path = e.Path
	default:
		d.Path = f.Path // a later move says where it went from here
	}
	for _, v := range f.Versions {
		if v.Commit <= c.Number {
			d.Version, d.Size, d.SHA256, d.ChangedBy = v.N, v.Size, v.SHA256, v.Author
			d.ChangedAt = v.At.UTC().Format(domain.TimeForm)
		}
	}
	d.Kind, d.MediaType, d.Tags = f.Kind, f.MediaType, append([]string{}, f.Tags...)
	if e.Said {
		d.Tags = append([]string{}, e.Tags...) // of the restored version, whatever came later
	}
	return &d
}

func told(st *domain.State, c domain.Commit) commit {
	out := commit{c.Number, c.At, c.Author, []change{}}
	for _, e := range c.Changes {
		// Muninn's own files are nobody's to know of. The commit stays, with its number, for whoever follows.
		if f := st.Files[e.File]; domain.Own(e.Path) || f != nil && domain.Own(f.Path) {
			continue
		}
		t := change{Op: e.Op, File: e.File}
		switch e.Op {
		case domain.OpPut, domain.OpMove, domain.OpRestore:
			t.described = describe(st, c, e)
		case domain.OpDrop:
			t.Versions = e.Versions
		case domain.OpTemplate:
			if e.ID != "" { // else the space was made from none
				t.Template = &domain.TemplateRef{ID: e.ID, Version: e.Version}
			}
		}
		out.Changes = append(out.Changes, t)
	}
	return out
}

// head reads the space's state for its number alone, so that nothing large stays in hand.
func head(ctx context.Context, rd *who.Reader) (uint64, error) {
	st, err := rd.State(ctx)
	if err != nil {
		return 0, err
	}
	return st.Head, nil
}

// await returns when the space may have a commit after after, when the wait has ended, or when the service stops.
// The caller then reads the store again, so that a hint that is missing or old costs at most the wait.
func (h *Handlers) await(ctx context.Context, rd *who.Reader, after uint64, wait time.Duration) error {
	release, err := h.waits.take(ctx, maxWaits)
	if err != nil {
		return err
	}
	defer release()
	timer := h.After
	if timer == nil {
		timer = time.After
	}
	now := h.Gate.Clock.Now()
	end, list := now.Add(wait), now.Add(listEvery)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.Stop:
			return nil
		case <-timer(lookEvery):
		}
		now = h.Gate.Clock.Now()
		if !now.Before(end) {
			return nil
		}
		hint, ok := rd.Hint(ctx)
		if ok && hint <= after || !ok && now.Before(list) {
			continue
		}
		if n, err := head(ctx, rd); err != nil || n > after {
			return err
		}
		list = now.Add(listEvery)
	}
}

func (h *Handlers) stopping() bool {
	select {
	case <-h.Stop:
		return true
	default:
		return false
	}
}

// changes answers the commits after a number, and waits for one if it is asked to.
func (h *Handlers) changes(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	page, err := httpx.ReadPage(r)
	if err != nil {
		return err
	}
	var after, wait int64
	var ok bool
	if q.Has("after") {
		if after, ok = number(q.Get("after")); !ok || after > math.MaxInt64/2 {
			return httpx.Invalid("after")
		}
	}
	if q.Has("wait") {
		if wait, ok = number(q.Get("wait")); !ok || wait > longestWait {
			return httpx.Invalid("wait")
		}
	}
	// A member's opening is recorded here, once, before anything is told.
	rd, err := h.reader(r, who.Opening{})
	if err != nil {
		return err
	}
	n, err := head(r.Context(), rd)
	if err != nil {
		return err
	}
	from := uint64(after)
	if from == n && wait > 0 && !h.stopping() {
		if err := h.await(r.Context(), rd, from, time.Duration(wait)*time.Second); err != nil {
			return err
		}
	}
	// Asked of the gate again: a consent that ended during the wait ends the answer here.
	st, err := rd.State(r.Context())
	if err != nil {
		return err
	}
	if from > st.Head {
		return domain.Gone(st.Head)
	}
	got, err := rd.Commits(r.Context(), from, min(st.Head, from+uint64(page.Limit)), st.Head)
	if err != nil {
		return err
	}
	out := make([]commit, len(got))
	for i, c := range got {
		out[i] = told(st, c)
	}
	return httpx.JSON(h.patient(w), http.StatusOK, map[string]any{"commits": out, "head": st.Head})
}
