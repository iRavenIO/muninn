package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/stretchr/testify/require"
)

const changesOf = root + "/me/changes"

// kept is what a reader of the feed has of a file.
type kept struct {
	Path, Kind, MediaType, SHA256 string
	Version                       int
	Size                          int64
}

// tree is a copy of a space as a reader keeps it, by file id.
type tree map[string]kept

type fed struct {
	Head    uint64 `json:"head"`
	Commits []struct {
		Number  uint64 `json:"number"`
		Changes []struct {
			Op        string `json:"op"`
			File      string `json:"file"`
			Path      string `json:"path"`
			Kind      string `json:"kind"`
			MediaType string `json:"media_type"`
			SHA256    string `json:"sha256"`
			Version   int    `json:"version"`
			Size      int64  `json:"size"`
		} `json:"changes"`
	} `json:"commits"`
}

func (w *world) feed(query string) (fed, answer) {
	w.t.Helper()
	got := w.get(changesOf + query)
	var f fed
	if got.status == 200 {
		require.NoError(w.t, json.Unmarshal(got.body, &f), "%s", got.body)
	}
	return f, got
}

// follow applies the feed from after until the head, a page at a time, as a reader does.
func (w *world) follow(t_ tree, after uint64, limit int) (uint64, int) {
	w.t.Helper()
	pages := 0
	for {
		w.clock.Add(time.Second) // the rate limit is not what is tried here
		f, got := w.feed("?after=" + strconv.FormatUint(after, 10) + "&limit=" + strconv.Itoa(limit))
		require.Equal(w.t, 200, got.status, "%s", got.body)
		pages++
		for _, c := range f.Commits {
			require.Equal(w.t, after+1, c.Number, "no commit is left out")
			after = c.Number
			for _, e := range c.Changes {
				switch {
				case e.Op == "delete" || e.Op == "purge":
					delete(t_, e.File)
				case (e.Op == "put" || e.Op == "move" || e.Op == "restore") && e.Path != "":
					t_[e.File] = kept{e.Path, e.Kind, e.MediaType, e.SHA256, e.Version, e.Size}
				}
			}
		}
		if after == f.Head {
			return after, pages
		}
		require.NotEmpty(w.t, f.Commits)
	}
}

// listed is the tree from the listing: what a reader begins with.
func (w *world) listed() tree {
	w.t.Helper()
	out, next := tree{}, ""
	for {
		w.clock.Add(time.Second)
		got := w.get(root + "/me/files?limit=200&after=" + next)
		require.Equal(w.t, 200, got.status, "%s", got.body)
		var page struct {
			Files []struct {
				ID        string `json:"id"`
				Path      string `json:"path"`
				Kind      string `json:"kind"`
				MediaType string `json:"media_type"`
				SHA256    string `json:"sha256"`
				Version   int    `json:"version"`
				Size      int64  `json:"size"`
			} `json:"files"`
			Next *string `json:"next_after"`
		}
		require.NoError(w.t, json.Unmarshal(got.body, &page))
		for _, f := range page.Files {
			out[f.ID] = kept{f.Path, f.Kind, f.MediaType, f.SHA256, f.Version, f.Size}
		}
		if page.Next == nil {
			return out
		}
		next = *page.Next
	}
}

// space is the caller's own space, for writing without a request.
func (w *world) space() *space.Space {
	w.t.Helper()
	id, err := space.NewID(w.tenant, w.user)
	require.NoError(w.t, err)
	h, err := space.ReadHeader(context.Background(), w.gate.Spaces.Objects, id)
	if err != nil {
		h, err = w.gate.Creator.Create(context.Background(), id)
	}
	require.NoError(w.t, err)
	return w.gate.Spaces.Space(id, h)
}

// mixed writes n commits of every kind of change, chosen by their number alone.
func mixed(t *testing.T, sp *space.Space, from, n int) {
	t.Helper()
	body := func(i int) io.Reader { return strings.NewReader("body " + strconv.Itoa(i)) }
	for i := from; i < from+n; i++ {
		st, err := sp.State(t.Context())
		require.NoError(t, err)
		var live, gone []*domain.File
		for _, id := range sortedFiles(st) {
			if f := st.Files[id]; f.DeletedAt == nil {
				live = append(live, f)
			} else {
				gone = append(gone, f)
			}
		}
		put := space.Change{Op: domain.OpPut, Path: "d" + strconv.Itoa(i%5) + "/f" + strconv.Itoa(i) + ".txt", Body: body(i)}
		changes := []space.Change{put}
		pick := func(from []*domain.File) *domain.File { return from[(i*7)%len(from)] }
		switch kind := i % 10; {
		case kind == 1 && len(live) > 0:
			f := pick(live)
			changes = []space.Change{{Op: domain.OpPut, FileID: f.ID, Path: f.Path, Base: f.Newest(), Body: body(i)}}
		case kind == 2 && len(live) > 0:
			f := pick(live)
			changes = []space.Change{{Op: domain.OpMove, FileID: f.ID, Base: f.Newest(), Path: "moved/" + strconv.Itoa(i)}}
		case kind == 3 && len(live) > 0:
			f := pick(live)
			changes = []space.Change{{Op: domain.OpDelete, FileID: f.ID, Base: f.Newest()}}
		case kind == 4 && len(gone) > 0:
			f := pick(gone)
			changes = []space.Change{{Op: domain.OpRestore, FileID: f.ID, Base: f.Newest()}}
		case kind == 5 && len(live) > 0:
			f := pick(live)
			changes = []space.Change{{Op: domain.OpRestore, FileID: f.ID, Base: f.Newest(), Version: f.Versions[0].N}}
		case kind == 6 && len(gone) > 0:
			f := pick(gone)
			changes = []space.Change{{Op: domain.OpPurge, FileID: f.ID, Base: f.Newest()}}
		case kind == 7 && len(live) > 1:
			a, b := live[(i*7)%len(live)], live[(i*7+1)%len(live)]
			changes = []space.Change{put, {Op: domain.OpMove, FileID: a.ID, Base: a.Newest(), Path: "moved/" + strconv.Itoa(i)},
				{Op: domain.OpDelete, FileID: b.ID, Base: b.Newest()}}
		case kind == 8 && len(live) > 0:
			f := pick(live)
			changes = []space.Change{{Op: domain.OpPurge, FileID: f.ID, Base: f.Newest()}}
		}
		_, _, err = sp.Commit(t.Context(), "user", changes)
		require.NoError(t, err, "commit %d", i)
	}
}

// sameTree writes commits and holds two readers against the space: one that follows from the start, and one that
// begins with the listing in the middle.
func sameTree(t *testing.T, w *world, commits, limit int) {
	t.Helper()
	sp := w.space()
	early := tree{}
	mixed(t, sp, 0, commits/4)
	at, _ := w.follow(early, 0, limit)
	mixed(t, sp, commits/4, commits/4)
	// The head is read first, then the listing; commits in between are applied a second time.
	w.clock.Add(time.Second)
	head := uint64(w.get(root + "/me").json(t)["head"].(float64))
	mixed(t, sp, commits/2, 20)
	late := w.listed()
	mixed(t, sp, commits/2+20, commits/2-20)
	want := w.listed()
	require.Greater(t, len(want), commits/20)
	_, pages := w.follow(early, at, limit)
	require.Greater(t, pages, 1)
	require.Equal(t, want, early)
	w.follow(late, head, limit)
	require.Equal(t, want, late)
	whole := tree{}
	end, _ := w.follow(whole, 0, 200)
	require.Equal(t, uint64(commits), end)
	require.Equal(t, want, whole)
}

func TestFollowChanges_SameTree(t *testing.T) {
	sameTree(t, newWorld(t), 160, 7)
}

func TestChanges_NoObjectNames(t *testing.T) {
	w := newWorld(t)
	id := w.file("a.md", 0, "one")
	w.put("a.md", 1, "two", "Idempotency-Key", "my-secret-key")
	require.Equal(t, 200, w.post(byID(id)+"/move", `{"path":"b","base":2}`).status)
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(id), nil, "odin-base", "2").status)
	require.Equal(t, 200, w.post(byID(id)+"/restore", `{"base":2,"version":1}`).status)
	_, got := w.feed("?after=0")
	require.Equal(t, 200, got.status, "%s", got.body)
	for _, never := range []string{"v/fil_", "object", "writer", "idem", "my-secret-key", "request"} {
		require.NotContains(t, string(got.body), never)
	}
	sp := w.space()
	st, err := sp.State(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, st.Done)
	for _, d := range st.Done {
		require.NotContains(t, string(got.body), d.Key)
		require.NotContains(t, string(got.body), d.Request)
	}
	require.NotContains(t, string(got.body), st.Writer)
	sum := func(s string) string { return st.Files[id].Versions[map[string]int{"one": 0, "two": 1}[s]].SHA256 }
	at := `"2026-03-01T12:00:00.000Z"`
	full := func(op, path, content string, version int) string {
		return `{"op":"` + op + `","file":"` + id + `","path":"` + path + `","kind":"note","media_type":"","version":` +
			strconv.Itoa(version) + `,"size":3,"sha256":"` + sum(content) + `","changed_at":` + at + `,"changed_by":"user","tags":[]}`
	}
	commit := func(n int, change string) string {
		return `{"number":` + strconv.Itoa(n) + `,"at":` + at + `,"author":"user","changes":[` + change + `]}`
	}
	require.JSONEq(t, `{"head":5,"commits":[`+strings.Join([]string{
		// What a change set is told as it was then; the path is as the change left it or as the file has it now.
		commit(1, full("put", "a.md", "one", 1)), commit(2, full("put", "a.md", "two", 2)),
		commit(3, full("move", "b", "two", 2)), commit(4, `{"op":"delete","file":"`+id+`"}`),
		commit(5, full("restore", "b", "one", 3))}, ",")+`]}`, string(got.body))

	// Of a purged file the feed says nothing but that it was: not its path, not its hash.
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(id)+"?purge=true", nil, "odin-base", "3").status)
	_, got = w.feed("?after=0")
	require.NotContains(t, string(got.body), "a.md")
	require.NotContains(t, string(got.body), `"sha256"`)
	require.Contains(t, string(got.body), `"op":"purge"`)
}

func TestChanges_Drop(t *testing.T) {
	w := newWorld(t)
	id := w.file("a", 0, "one")
	w.file("a", 1, "two")
	_, _, err := w.space().Commit(t.Context(), "muninn", []space.Change{{Op: domain.OpDrop, FileID: id, Versions: []int{1}}})
	require.NoError(t, err)
	_, got := w.feed("?after=2")
	require.JSONEq(t, `{"head":3,"commits":[{"number":3,"at":"2026-03-01T12:00:00.000Z","author":"muninn",
		"changes":[{"op":"drop","file":"`+id+`","versions":[1]}]}]}`, string(got.body))
}

func TestChanges_Query(t *testing.T) {
	w := newWorld(t)
	_, got := w.feed("")
	require.JSONEq(t, `{"head":0,"commits":[]}`, string(got.body))
	w.file("a", 0, "x")
	w.file("b", 0, "x")
	f, _ := w.feed("?limit=1")
	require.Len(t, f.Commits, 1)
	require.Equal(t, uint64(2), f.Head)
	f, _ = w.feed("?after=2")
	require.Empty(t, f.Commits)
	for _, bad := range []string{"?after=-1", "?after=x", "?wait=61", "?wait=-1", "?wait=x", "?limit=0", "?limit=201"} {
		_, got = w.feed(bad)
		require.Equal(t, "invalid_request", got.code(t), bad)
	}
}

// Commits that are gone behind a snapshot are told, never passed over.
func TestChanges_Gone(t *testing.T) {
	w := newWorld(t)
	for i := range 6 {
		w.file("f"+strconv.Itoa(i), 0, "x")
	}
	sp := w.space()
	_, err := sp.WriteSnapshot(t.Context())
	require.NoError(t, err)
	w.file("g", 0, "x")
	logs := w.mem.under("/log/")
	delete(w.mem.objects, logs[0])
	delete(w.mem.objects, logs[2])
	for _, after := range []string{"0", "1", "2", "8"} { // 8 is past the head: a position of another log
		_, got := w.feed("?after=" + after)
		require.Equal(t, 410, got.status, "%s %s", after, got.body)
		require.Equal(t, "changes_gone", got.code(t))
		require.Equal(t, 7.0, got.detail(t, "head"))
	}
	f, _ := w.feed("?after=3")
	require.Len(t, f.Commits, 4)
	// The reader begins again from the listing.
	require.Len(t, w.listed(), 7)
	// A commit that is gone with no snapshot after it is a broken log, not an old one.
	delete(w.mem.objects, logs[6])
	_, got := w.feed("?after=6")
	require.Equal(t, 500, got.status, "%s", got.body)
}

// pending is a request that is under way.
type pending struct {
	cancel context.CancelFunc
	done   chan answer
}

func (w *world) start(token, path string) pending {
	ctx, cancel := context.WithCancel(context.Background())
	p := pending{cancel, make(chan answer, 1)}
	req, err := http.NewRequestWithContext(ctx, "GET", w.base+path, nil)
	require.NoError(w.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	// A client sends a GET again on its own when a kept connection closes without an answer: none is kept here.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	go func() {
		defer close(p.done)
		res, err := client.Do(req)
		if err != nil {
			return
		}
		defer func() { _ = res.Body.Close() }()
		if b, err := io.ReadAll(res.Body); err == nil {
			p.done <- answer{res.StatusCode, res.Header, b}
		}
	}()
	w.t.Cleanup(cancel)
	return p
}

// tick waits until a request asks for its next timer, and gives it.
func (w *world) tick() chan time.Time {
	w.t.Helper()
	select {
	case c := <-w.ticks:
		return c
	case <-time.After(30 * time.Second):
		require.FailNow(w.t, "no request waits")
		return nil
	}
}

func (w *world) answered(p pending) answer {
	w.t.Helper()
	select {
	case a, ok := <-p.done:
		require.True(w.t, ok, "the request failed")
		return a
	case <-time.After(30 * time.Second):
		require.FailNow(w.t, "the request is not answered")
		return answer{}
	}
}

// stays says that the request looked and waits on.
func (w *world) stays(p pending, timer chan time.Time) chan time.Time {
	w.t.Helper()
	timer <- time.Time{}
	select {
	case c := <-w.ticks:
		return c
	case a := <-p.done:
		require.FailNow(w.t, "answered", "%s", a.body)
		return nil
	}
}

func numbers(t *testing.T, a answer) []uint64 {
	t.Helper()
	require.Equal(t, 200, a.status, "%s", a.body)
	var f fed
	require.NoError(t, json.Unmarshal(a.body, &f))
	out := []uint64{}
	for _, c := range f.Commits {
		out = append(out, c.Number)
	}
	return out
}

func TestChanges_Wait_ReturnsOnNewCommit(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, "x")
	p := w.start(w.token, changesOf+"?after=1&wait=60")
	timer := w.stays(p, w.tick())
	w.file("b", 0, "x")
	timer <- time.Time{}
	require.Equal(t, []uint64{2}, numbers(t, w.answered(p)))
	// What is there already is answered at once.
	require.Equal(t, []uint64{2}, numbers(t, w.get(changesOf+"?after=1&wait=60")))
	require.Empty(t, w.ticks)

	p = w.start(w.token, changesOf+"?after=2&wait=30")
	timer = w.tick()
	w.clock.Add(29 * time.Second)
	timer = w.stays(p, timer)
	w.clock.Add(time.Second)
	timer <- time.Time{}
	require.Empty(t, numbers(t, w.answered(p)), "the wait has ended")
}

// The hint in the cache paces the looking and is never believed to the end.
func TestChanges_Wait_WithoutAHint(t *testing.T) {
	for name, hint := range map[string]func(w *world, key string){
		"missing": func(w *world, key string) { require.NoError(t, w.gate.Spaces.Cache.Del(t.Context(), key)) },
		"old": func(w *world, key string) {
			require.NoError(t, w.gate.Spaces.Cache.Set(t.Context(), key, "1", time.Hour))
		},
	} {
		w := newWorld(t)
		w.file("a", 0, "x")
		p := w.start(w.token, changesOf+"?after=1&wait=30")
		timer := w.tick()
		w.file("b", 0, "x")
		hint(w, cache.Key("muninn", "head", w.user))
		lists := 0
		w.mem.mu.Lock()
		w.mem.onList = func() { lists++ }
		w.mem.mu.Unlock()
		timer = w.stays(p, timer)
		require.Zero(t, lists, "%s: not at every look", name)
		w.clock.Add(5 * time.Second)
		if name == "old" {
			// An old hint says that nothing is new: the end of the wait looks at the store all the same.
			timer = w.stays(p, timer)
			w.clock.Add(25 * time.Second)
		}
		timer <- time.Time{}
		require.Equal(t, []uint64{2}, numbers(t, w.answered(p)), name)
	}
}

func TestChanges_Wait_EndsWithTheCallerAndTheService(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, "x")
	path := changesOf + "?after=1&wait=60"
	var all []pending
	for range maxWaits {
		all = append(all, w.start(w.token, path))
		w.tick()
	}
	got := w.get(path)
	require.Equal(t, 429, got.status, "%s", got.body)
	require.Equal(t, "rate_limited", got.code(t))
	require.NotEmpty(t, got.header.Get("Retry-After"))
	require.Equal(t, 200, w.get(changesOf+"?after=0&wait=60").status, "what needs no waiting is not counted")
	// Another caller is not held back by this one.
	_, member := w.member("owner")
	other := w.start(member, root+"/"+w.user+"/changes?after=1&wait=60")
	w.tick()
	for _, p := range all {
		p.cancel()
	}
	require.Eventually(t, func() bool { return w.h.waits.total() == 1 }, 30*time.Second, time.Millisecond,
		"a wait whose caller has gone ends")
	p := w.start(w.token, path)
	w.tick()
	close(w.stop)
	require.Empty(t, numbers(t, w.answered(p)))
	require.Empty(t, numbers(t, w.answered(other)))
	require.Empty(t, numbers(t, w.get(path)), "a service that stops waits for nothing")
	require.Zero(t, w.h.waits.total())
}

func TestChanges_Member(t *testing.T) {
	w := newWorld(t)
	w.file("secret.md", 0, "x")
	_, owner := w.member("owner")
	_, reader := w.member("reader")
	path := root + "/" + w.user + "/changes"
	require.Equal(t, "forbidden", w.do(reader, "GET", path, nil).code(t))
	records := func() []any { return w.get(root + "/me/access").json(t)["records"].([]any) }
	require.Equal(t, 200, w.do(owner, "GET", path, nil).status)
	require.Len(t, records(), 1)
	require.Nil(t, records()[0].(map[string]any)["file"])

	w.mode = "consent"
	require.Equal(t, "consent_needed", w.do(owner, "GET", path, nil).code(t))
	w.consents.live.Store(true)
	w.clock.Add(time.Second)
	p := w.start(owner, path+"?after=1&wait=60")
	timer := w.stays(p, w.tick())
	require.Len(t, records(), 2, "once, however long it waits")
	w.consents.live.Store(false)
	w.file("more.md", 0, "x")
	timer <- time.Time{}
	got := w.answered(p)
	require.Equal(t, "consent_needed", got.code(t), "%s", got.body)
	require.NotContains(t, string(got.body), "more.md")

	// And one whose wait ends with nothing new.
	w.consents.live.Store(true)
	p = w.start(owner, path+"?after=2&wait=60")
	timer = w.tick()
	w.consents.live.Store(false)
	w.clock.Add(time.Minute)
	timer <- time.Time{}
	require.Equal(t, "consent_needed", w.answered(p).code(t))
}

// A write limit of the server does not close a wait.
func TestChanges_Wait_NoWriteLimit(t *testing.T) {
	w := newWorld(t)
	w.file("a", 0, "x")
	w.limitWrites(time.Nanosecond)
	p := w.start(w.token, changesOf+"?after=1&wait=60")
	timer := w.tick()
	w.clock.Add(time.Minute)
	timer <- time.Time{}
	require.Empty(t, numbers(t, w.answered(p)))
}
