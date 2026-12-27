package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/muninn/internal/index"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// scripts is the fake cache with the one script that a lease runs.
type scripts struct{ *testkit.FakeCache }

func (s scripts) Run(ctx context.Context, _ *cache.Script, keys []string, args ...any) (any, error) {
	v, ok, err := s.Get(ctx, keys[0])
	if err != nil || !ok || len(args) != 1 || v != args[0] {
		return int64(0), err
	}
	return int64(1), s.Del(ctx, keys[0])
}

// indexer is the service `index` beside this one.
func (w *world) indexer() *index.Worker {
	clk := w.h.Gate.Clock
	c := scripts{w.cache}
	// A copy of its own: what it forgets this service still holds.
	spaces := &space.Spaces{Objects: w.mem, Cache: c, Queue: w.queue, Keys: seal.NewKeys(w.keys, clk, func() time.Duration { return time.Hour }), Clock: clk,
		Conditional: func() bool { return true }, CacheBytes: func() int64 { return 1 << 30 }, Hold: func() time.Duration { return time.Hour },
		Limits: func(bool) space.Limits { return space.Limits{SpaceBytes: w.bytes, FileBytes: w.fileBytes} }}
	now := func(context.Context) (time.Time, error) { return clk.Now(), nil }
	return &index.Worker{Spaces: spaces, Tenant: w.issuer.Tenant, Cache: c, Clock: clk, Other: now, StoreTime: now,
		Dead:  func(context.Context, string) (bool, error) { return false, nil },
		Again: func(context.Context, string) error { return nil }, Ready: func() bool { return true },
		Policy: func() space.Policy {
			return space.Policy{KeepFor: 90 * 24 * time.Hour, KeepCount: 20, TrashFor: 30 * 24 * time.Hour}
		},
		Bounds: func() vec.Bounds { return vec.Bounds{Rows: 1000, Bytes: 8 << 20} }, Memory: func() int64 { return 1 << 30 }, Embed: w.h.Embed, Orders: w.h.Gate.Orders.(*whotest.Orders)}
}

// catchUp lets the index follow all that was written.
func (w *world) catchUp() {
	w.t.Helper()
	i := w.indexer()
	for _, m := range w.queue.Sent("odin.muninn.space.changed") {
		require.NoError(w.t, i.Changed(w.t.Context(), m.Message))
	}
	require.NoError(w.t, i.Look(w.t.Context()))
	require.NoError(w.t, i.Look(w.t.Context()))
}

func (w *world) huginn() *embedtest.Huginn {
	h := embedtest.New(w.t)
	w.h.Embed = h.Client()
	return h
}

// write puts a file into a space as the caller with this name in it, and gives its id.
func (w *world) write(user, in, path, text string, tags ...string) string {
	w.t.Helper()
	a, err := w.h.Gate.Resolve(w.t.Context(), credential.Caller{Kind: credential.User, User: user}, in, true)
	require.NoError(w.t, err)
	wr, err := a.Write()
	require.NoError(w.t, err)
	if len(tags) > 0 {
		text = "---\ntags: [" + strings.Join(tags, ", ") + "]\n---\n" + text
	}
	_, r, err := wr.Commit(w.t.Context(), []space.Change{{Op: domain.OpPut, Path: path, Body: strings.NewReader(text), Size: int64(len(text))}})
	require.NoError(w.t, err)
	return r[0].File
}

type searched struct {
	Hits []struct {
		File, Path, Heading, Text string
		Version                   int
		Score                     float64
	}
	Commit  uint64
	Meaning bool
}

func (w *world) search(token, in string, body map[string]any) searched {
	w.t.Helper()
	b, err := json.Marshal(body)
	require.NoError(w.t, err)
	got := w.do(token, "POST", in+"/search", string(b))
	require.Equal(w.t, 200, got.status, "%s", got.body)
	var out searched
	require.NoError(w.t, json.Unmarshal(got.body, &out))
	return out
}

func (s searched) files() []string {
	out := []string{}
	for _, h := range s.Hits {
		out = append(out, h.File)
	}
	return out
}

func TestMeaning_Finds(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	car := w.write(w.user, "me", "a.md", "# Garage\nthe automobile is red")
	cat := w.write(w.user, "me", "b.md", "a feline sleeps")
	w.catchUp()
	h.Calls()

	require.Empty(t, w.search(w.token, "me", map[string]any{"q": "kitten", "mode": "words"}).Hits)
	require.Empty(t, h.Calls(), "a search of words asks nobody")
	got := w.search(w.token, "me", map[string]any{"q": "kitten", "mode": "meaning", "k": 1})
	require.Equal(t, []string{cat}, got.files())
	require.True(t, got.Meaning)
	require.Equal(t, []embedtest.Call{{Tag: embed.Query, Model: embedtest.Name, Texts: []string{"kitten"}}}, h.Calls())
	got = w.search(w.token, "me", map[string]any{"q": "vehicle", "k": 1})
	require.Equal(t, []string{car}, got.files())
	require.Equal(t, "Garage", got.Hits[0].Heading)
	require.Equal(t, "the automobile is red", got.Hits[0].Text)
	require.Equal(t, "a.md", got.Hits[0].Path)
	require.Equal(t, 1, got.Hits[0].Version)

	// Huginn is away: the words are searched and it is said; who asked for the meaning alone is told.
	h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
	got = w.search(w.token, "me", map[string]any{"q": "automobile"})
	require.Equal(t, []string{car}, got.files())
	require.False(t, got.Meaning)
	a := w.post("me/search", map[string]any{"q": "automobile", "mode": "meaning"})
	require.Equal(t, 503, a.status)
	require.Equal(t, "store_unavailable away", a.said(t))

	// Another name than the one of the vectors: a question of one compares to nothing of the other, and is not sent.
	h.Set(func(h *embedtest.Huginn) { h.Status, h.Name = 0, "other" })
	h.Calls()
	require.False(t, w.search(w.token, "me", map[string]any{"q": "automobile"}).Meaning)
	require.Equal(t, "embed_unavailable changed", w.post("me/search", map[string]any{"q": "automobile", "mode": "meaning"}).said(t))
	require.Empty(t, h.Calls())
}

func TestNoEmbedName_WordsOnly_SaysSo(t *testing.T) {
	w := newWorld(t)
	id := w.write(w.user, "me", "a.md", "some words")
	w.catchUp()
	got := w.search(w.token, "me", map[string]any{"q": "words"})
	require.Equal(t, []string{id}, got.files())
	require.False(t, got.Meaning)
	a := w.post("me/search", map[string]any{"q": "words", "mode": "meaning"})
	require.Equal(t, 409, a.status)
	require.Equal(t, "embed_unavailable", a.said(t))
}

func TestSearch_Filters(t *testing.T) {
	w := newWorld(t)
	w.huginn()
	a := w.write(w.user, "me", "notes/a.md", "apple", "Red", "round")
	b := w.write(w.user, "me", "notes/b.md", "apple", "red")
	c := w.write(w.user, "me", "texts/c.txt", "apple")
	w.catchUp()
	for name, x := range map[string]struct {
		with map[string]any
		want []string
	}{
		"none":     {nil, []string{a, b, c}},
		"prefix":   {map[string]any{"prefix": "notes/"}, []string{a, b}},
		"kinds":    {map[string]any{"kinds": []string{"text"}}, []string{c}},
		"tag":      {map[string]any{"tags": []string{"red"}}, []string{a, b}},
		"all tags": {map[string]any{"tags": []string{"red", "round"}}, []string{a}},
		"nothing":  {map[string]any{"prefix": "none/"}, []string{}},
		"k":        {map[string]any{"prefix": "texts/", "k": 1}, []string{c}},
	} {
		for _, mode := range []string{"words", "meaning", "hybrid"} {
			body := map[string]any{"q": "apple", "mode": mode}
			for k, v := range x.with {
				body[k] = v
			}
			require.ElementsMatch(t, x.want, w.search(w.token, "me", body).files(), "%s %s", name, mode)
		}
	}
	for _, body := range []string{`{}`, `{"q":""}`, `{"q":" "}`, `{"q":"a","k":0}`, `{"q":"a","k":51}`, `{"q":"a","mode":"sql"}`, `{"q":"a","kinds":["x"]}`,
		`{"q":"a","tags":"red"}`, `{"q":"a","other":1}`, `{"q":"` + strings.Repeat("a", 2001) + `"}`, `[]`, ``} {
		got := w.do(w.token, "POST", "me/search", body)
		require.Equal(t, 400, got.status, "%s", body)
		require.Contains(t, got.said(t), "invalid_request")
	}
}

// What is deleted since the index was written is not told, though the index still has it.
func TestDeletedFile_NotFoundAfterCatchUp(t *testing.T) {
	w := newWorld(t)
	w.huginn()
	id := w.write(w.user, "me", "a.md", "secret apple")
	kept := w.write(w.user, "me", "b.md", "apple pie")
	w.catchUp()
	require.ElementsMatch(t, []string{id, kept}, w.search(w.token, "me", map[string]any{"q": "apple"}).files())
	require.Equal(t, 200, w.do(w.token, "DELETE", "me/files/"+id, "", "odin-base", "1").status)
	for range 2 {
		for _, mode := range []string{"words", "meaning", "hybrid"} {
			require.Equal(t, []string{kept}, w.search(w.token, "me", map[string]any{"q": "apple", "mode": mode}).files(), mode)
		}
		w.catchUp()
	}
}

func TestAnswerNamesCommit(t *testing.T) {
	w := newWorld(t)
	w.write(w.user, "me", "a.md", "apple")
	require.Zero(t, w.search(w.token, "me", map[string]any{"q": "apple"}).Commit, "nothing was indexed yet")
	w.catchUp()
	first := w.search(w.token, "me", map[string]any{"q": "apple"}).Commit
	require.NotZero(t, first)
	w.write(w.user, "me", "b.md", "pear")
	got := w.search(w.token, "me", map[string]any{"q": "pear"})
	require.Empty(t, got.Hits)
	require.Equal(t, first, got.Commit, "it does not claim what it has not seen")
	w.catchUp()
	require.Greater(t, w.search(w.token, "me", map[string]any{"q": "pear"}).Commit, first)
}

// Two users and three shared spaces have the same words. Each caller finds what lies in the space that was asked, and
// only when the right to read it is there; what may not be read looks like what is not there.
func TestSearch_NoOtherSpace(t *testing.T) {
	w := newWorld(t)
	w.huginn()
	other := ids.New("usr")
	w.issuer.User(t, other, nil)
	token := w.issuer.Token(t, map[string]any{"sub": other})
	open, closed := ids.New("spc"), ids.New("spc")
	group := ids.New("grp")
	writer := ids.New("usr")
	w.issuer.User(t, writer, map[string]any{"groups": []string{group}})
	w.shared[open] = domain.SharedSpace{ID: open, Name: "open", Everyone: true, Write: []string{group}}
	w.shared[closed] = domain.SharedSpace{ID: closed, Name: "closed", Read: []string{group}, Write: []string{group}}
	w.make(open)
	w.make(closed)
	by := w.issuer.Token(t, map[string]any{"sub": writer, "groups": []string{group}})
	where := map[string]string{"mine": "me", "theirs": "me", "open": open, "closed": closed}
	as := map[string]string{"mine": w.token, "theirs": token, "open": by, "closed": by}
	for name, in := range where {
		got := w.do(as[name], "POST", in+"/memory", `{"text":"apple of `+name+`"}`)
		require.Equal(t, 201, got.status, "%s", got.body)
	}
	w.catchUp()

	for name, in := range where {
		for _, mode := range []string{"words", "meaning", "hybrid"} {
			got := w.search(as[name], in, map[string]any{"q": "apple", "mode": mode, "k": 50})
			require.Len(t, got.Hits, 1, "%s %s", name, mode)
			require.Equal(t, "apple of "+name, got.Hits[0].Text)
		}
		got := w.do(as[name], "POST", in+"/memory/recall", `{"q":"apple","k":50}`)
		require.Equal(t, 200, got.status, "%s", got.body)
		require.Len(t, got.json(t)["items"], 1)
		require.Contains(t, string(got.body), "apple of "+name)
	}
	require.Len(t, w.search(token, open, map[string]any{"q": "apple"}).Hits, 1, "everyone reads it")

	for _, in := range []string{w.user, closed, ids.New("usr"), ids.New("spc")} {
		for _, path := range []string{"/search", "/memory/recall"} {
			got := w.do(token, "POST", in+path, `{"q":"apple"}`)
			require.Equal(t, 404, got.status, "%s", got.body)
			require.Equal(t, "space_not_found", got.said(t))
			require.NotContains(t, string(got.body), "apple")
		}
		require.Equal(t, 404, w.do(token, "GET", in+"/memory", "").status)
		require.Equal(t, 404, w.do(token, "POST", in+"/memory", `{"text":"x"}`).status)
	}
	require.Equal(t, 401, w.do("nonsense", "POST", "me/search", `{"q":"apple"}`).status)
	require.Equal(t, 403, w.do(token, "POST", open+"/memory", `{"text":"x"}`).status, "who may read may not write")

	// The items of one space are not to be had through another one.
	id := w.do(w.token, "GET", "me/memory", "").json(t)["items"].([]any)[0].(map[string]any)["id"].(string)
	for _, c := range [][2]string{{"GET", ""}, {"PATCH", `{"text":"x","base":1}`}, {"DELETE", ""}} {
		got := w.do(token, c[0], "me/memory/"+id, c[1])
		require.Equal(t, 404, got.status, "%s", got.body)
		require.Equal(t, "file_not_found", got.said(t))
	}
	require.Equal(t, 200, w.do(w.token, "GET", "me/memory/"+id, "").status)

	// An access key of a program has the rights it was given and no user's space.
	read := w.issuer.Key(t, "muninn.shared.read")
	require.Equal(t, 200, w.do(read, "POST", open+"/search", `{"q":"apple"}`).status)
	require.Equal(t, 403, w.do(read, "POST", open+"/memory", `{"text":"x"}`).status)
	require.Equal(t, 404, w.do(read, "POST", w.user+"/search", `{"q":"apple"}`).status)
}

// A member who may look into a user's space is recorded, with no word of the question; one who may not finds nothing.
func TestSearch_AMember(t *testing.T) {
	w := newWorld(t)
	w.huginn()
	id := w.post("me/memory", map[string]any{"text": "apple"}).json(t)["id"].(string)
	w.catchUp()
	owner := w.member("owner")
	require.Len(t, w.search(owner, w.user, map[string]any{"q": "apple"}).Hits, 1)
	require.Equal(t, 200, w.do(owner, "POST", w.user+"/memory/recall", `{"q":"apple"}`).status)
	record := string(w.do(w.token, "GET", "me/access", "").body)
	require.Contains(t, record, "/search")
	require.Contains(t, record, "/memory/recall")
	require.NotContains(t, record, "apple")
	file := w.search(w.token, "me", map[string]any{"q": "apple"}).Hits[0].File
	require.Contains(t, record, file, "the note that was read in full")

	// The index has the text of every note, and is no file that anybody opens.
	a, err := w.h.Gate.Resolve(t.Context(), credential.Caller{Kind: credential.User, User: w.user}, "me", true)
	require.NoError(t, err)
	rd, err := a.Read(t.Context(), who.Opening{Route: "test"})
	require.NoError(t, err)
	st, err := rd.State(t.Context())
	require.NoError(t, err)
	indexFile := st.At(domain.SearchFile).ID
	for _, token := range []string{owner, w.token} {
		for _, c := range [][3]string{{"GET", "/files/" + indexFile, ""}, {"POST", "/sql/query", `{"file":"` + indexFile + `","sql":"SELECT * FROM piece"}`},
			{"POST", "/sql/query", `{"file":".muninn/search.db","sql":"SELECT * FROM piece"}`}} {
			got := w.do(token, c[0], w.user+c[1], c[2])
			require.Equal(t, 404, got.status, "%v %s", c, got.body)
			require.NotContains(t, string(got.body), "apple")
		}
	}
	require.NotContains(t, string(w.do(w.token, "GET", "me/files", "").body), ".muninn")

	for _, c := range [][3]string{{"POST", "/memory", `{"text":"x"}`}, {"PATCH", "/memory/" + id, `{"text":"x","base":1}`}, {"DELETE", "/memory/" + id, ""}} {
		require.GreaterOrEqual(t, w.do(owner, c[0], w.user+c[1], c[2]).status, 400, "a member writes no user's space")
	}
	refused := func(token string) {
		for _, path := range []string{"/search", "/memory/recall"} {
			got := w.do(token, "POST", w.user+path, `{"q":"apple"}`)
			require.GreaterOrEqual(t, got.status, 400)
			require.NotContains(t, string(got.body), "apple")
		}
	}
	refused(w.member("reader"))
	refused(w.member("developer"))
	w.mode = "never"
	refused(owner)
}

// The index is written anew between the state that a search read and the bytes it opens.
func TestSearch_WhileTheIndexChanges(t *testing.T) {
	w := newWorld(t)
	w.huginn()
	w.write(w.user, "me", "a.md", "apple one")
	w.catchUp()
	var n atomic.Int64
	w.h.opened = func() {
		if n.Add(1) == 1 {
			w.write(w.user, "me", "b.md", "apple two")
			w.catchUp()
		}
	}
	got := w.search(w.token, "me", map[string]any{"q": "apple"})
	require.NotEmpty(t, got.Hits)
	require.Len(t, w.search(w.token, "me", map[string]any{"q": "apple"}).Hits, 2)
}

// The texts of a collection that Muninn makes the vectors of.
func TestCollection_ThatIsEmbedded(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	made := w.post("me/collections", map[string]any{"path": "c", "embed": true})
	require.Equal(t, 201, made.status, "%s", made.body)
	require.EqualValues(t, 64, made.json(t)["dimension"])
	require.Equal(t, true, made.json(t)["embed"])
	at := "me/collections/" + made.json(t)["id"].(string)
	put := func(items ...map[string]any) answer { return w.post(at+"/items", map[string]any{"items": items}) }
	h.Calls()
	got := put(map[string]any{"id": "a", "text": "a red automobile"}, map[string]any{"id": "b", "text": "a kitten"})
	require.Equal(t, 200, got.status, "%s", got.body)
	calls := h.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, embed.Collection, calls[0].Tag)
	near := w.post(at+"/query", map[string]any{"text": "cat", "k": 1})
	require.Equal(t, 200, near.status, "%s", near.body)
	require.Contains(t, string(near.body), "a kitten")
	require.Equal(t, embed.Query, h.Calls()[0].Tag)

	for name, a := range map[string]answer{
		"an item with a vector":   put(map[string]any{"id": "c", "text": "x", "vector": make([]float32, 64)}),
		"an item without a text":  put(map[string]any{"id": "c"}),
		"an item of an empty one": put(map[string]any{"id": "c", "text": " "}),
		"a query of nothing":      w.post(at+"/query", map[string]any{"k": 1}),
		"a query of both":         w.post(at+"/query", map[string]any{"k": 1, "text": "x", "vector": make([]float32, 64)}),
	} {
		require.Equal(t, 400, a.status, "%s: %s", name, a.body)
	}
	require.Empty(t, h.Calls())

	// Huginn is away: nothing is stored. Another length: refused, told, and nothing is stored. Another name: stored with the
	// vectors of the old one, as long as that answers.
	count := func() any { return w.do(w.token, "GET", at, "").json(t)["items"] }
	h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
	require.Equal(t, 503, put(map[string]any{"id": "c", "text": "x"}).status)
	h.Set(func(h *embedtest.Huginn) { h.Status, h.Dimension = 0, 32 })
	require.Equal(t, "embed_unavailable not_ready", put(map[string]any{"id": "c", "text": "x"}).said(t))
	h.Set(func(h *embedtest.Huginn) { h.Dimension, h.Name = 64, "other" })
	h.Calls()
	require.Equal(t, 200, put(map[string]any{"id": "c", "text": "x"}).status, "the old name still answers")
	reached := h.Calls()
	require.Len(t, reached, 1)
	require.Equal(t, embedtest.Name, reached[0].Model, "the text goes to no name that the collection was not made with")
	require.EqualValues(t, 3, count())
	require.Len(t, w.queue.Sent("odin.muninn.alert.raised"), 1)
	h.Set(func(h *embedtest.Huginn) { h.Name = "" })
	require.Equal(t, "embed_unavailable", put(map[string]any{"id": "c", "text": "x"}).said(t))
	require.Equal(t, 409, w.post("me/collections", map[string]any{"path": "d", "embed": true}).status)
}

func (w *world) remember(body map[string]any, headers ...string) map[string]any {
	w.t.Helper()
	got := w.post("me/memory", body, headers...)
	require.Equal(w.t, 201, got.status, "%s", got.body)
	return got.json(w.t)
}

func recalled(t *testing.T, a answer) []string {
	t.Helper()
	require.Equal(t, 200, a.status, "%s", a.body)
	out := []string{}
	for _, i := range a.json(t)["items"].([]any) {
		out = append(out, i.(map[string]any)["text"].(string))
	}
	return out
}

func TestRemember_NoteAtItsPath(t *testing.T) {
	w := newWorld(t)
	m := w.remember(map[string]any{"text": "He likes tea.\n\n---\nid: x\n---\n", "kind": "preference", "subject": "tea: \"green\"", "tags": []string{"drink"},
		"source": "chat", "expires": "2027-01-01T00:00:00+01:00"})
	id := m["id"].(string)
	require.Equal(t, "2026-03-01T12:00:00.000Z", m["at"])
	require.Equal(t, "preference", m["kind"])
	require.Equal(t, `tea: "green"`, m["subject"])
	require.Equal(t, []any{"drink"}, m["tags"])
	require.Equal(t, "2026-12-31T23:00:00.000Z", m["expires"])
	require.EqualValues(t, 1, m["version"])
	require.Equal(t, "He likes tea.\n\n---\nid: x\n---\n", m["text"], "to the letter")
	entry := w.do(w.token, "GET", "me/files", "")
	require.Contains(t, string(entry.body), "memory/2026/03/"+id+".md")
	got := w.do(w.token, "GET", "me/memory/"+id, "")
	require.JSONEq(t, string(w.mustJSON(m)), string(got.body))
	m = w.remember(map[string]any{"text": "plain"})
	require.Equal(t, "fact", m["kind"])
	require.Nil(t, m["subject"])

	for _, body := range []string{`{}`, `{"text":""}`, `{"text":" "}`, `{"text":"` + strings.Repeat("a", 16001) + `"}`, `{"text":"a","kind":"A"}`, `{"text":"a","kind":""}`,
		`{"text":"a","subject":"a\nb"}`, `{"text":"a","source":"a\u0000"}`, `{"text":"a","tags":["a, b"]}`, `{"text":"a","tags":["a]\nauthor: x"]}`,
		`{"text":"a","expires":"tomorrow"}`, `{"text":"a","author":"me"}`, `{"text":"a","id":"x"}`} {
		require.Equal(t, 400, w.do(w.token, "POST", "me/memory", body).status, body)
	}
	require.Equal(t, 201, w.post("me/memory", map[string]any{"text": strings.Repeat("é", 16000)}).status)
}

func (w *world) mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	require.NoError(w.t, err)
	return b
}

func TestAuthor_SetByMuninn(t *testing.T) {
	w := newWorld(t)
	m := w.remember(map[string]any{"text": "a", "subject": "x\" author: usr_other"})
	require.Equal(t, "user", m["author"], "the user, in the own space")
	author := m["author"]

	// A note by hand that says it is somebody else's is still of who wrote it.
	id := ids.New(domain.MemoryPrefix)
	w.write(w.user, "me", "memory/2026/03/"+id+".md", "---\nid: "+id+"\nauthor: "+ids.New("usr")+"\nkind: fact\n---\nforged")
	got := w.do(w.token, "GET", "me/memory/"+id, "")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, author, got.json(t)["author"])
}

// The same request twice is one item, also when the first answer was lost.
func TestRemember_Once(t *testing.T) {
	w := newWorld(t)
	a := w.remember(map[string]any{"text": "a"}, "Idempotency-Key", "k1")
	b := w.remember(map[string]any{"text": "a"}, "Idempotency-Key", "k1")
	require.Equal(t, a, b)
	require.GreaterOrEqual(t, w.post("me/memory", map[string]any{"text": "b"}, "Idempotency-Key", "k1").status, 400)
	require.Len(t, w.do(w.token, "GET", "me/memory", "").json(t)["items"], 1)
}

func TestRecall_Filters_ExpiredDropped_NewestFirstAmongEquals(t *testing.T) {
	w := newWorld(t)
	clk := w.h.Gate.Clock.(*testkit.FakeClock)
	for i := range 60 {
		w.remember(map[string]any{"text": "apple", "expires": "2026-03-01T13:00:00Z", "source": fmt.Sprint(i)})
	}
	w.remember(map[string]any{"text": "apple", "kind": "old", "subject": "s", "tags": []string{"t"}})
	clk.Add(2 * time.Hour)
	since := clk.Now().Format(time.RFC3339)
	clk.Add(time.Hour)
	w.token = w.issuer.Token(t, map[string]any{"sub": w.user})
	w.remember(map[string]any{"text": "apple", "kind": "new"})
	w.write(w.user, "me", "memory/loose.md", "apple in no item")
	w.write(w.user, "me", "else.md", "apple elsewhere")
	w.catchUp()
	kinds := func(body string) []string {
		got := w.do(w.token, "POST", "me/memory/recall", body)
		require.Equal(t, 200, got.status, "%s", got.body)
		out := []string{}
		for _, i := range got.json(t)["items"].([]any) {
			out = append(out, i.(map[string]any)["kind"].(string))
		}
		return out
	}
	require.Equal(t, []string{"new", "old"}, kinds(`{"q":"apple"}`), "sixty that expired take no place")
	require.Equal(t, []string{"new"}, kinds(`{"q":"apple","since":"`+since+`"}`))
	require.Equal(t, []string{"old"}, kinds(`{"q":"apple","kinds":["old"]}`))
	require.Equal(t, []string{"old"}, kinds(`{"q":"apple","subject":"s"}`))
	require.Equal(t, []string{"old"}, kinds(`{"q":"apple","tags":["t"]}`))
	require.Empty(t, kinds(`{"q":"apple","tags":["t"],"kinds":["new"]}`))
	require.Len(t, kinds(`{"q":"apple","k":1}`), 1)
	for _, body := range []string{`{"q":""}`, `{"q":"a","since":"x"}`, `{"q":"a","kinds":["A"]}`, `{"q":"a","k":51}`, `{"q":"a","mode":"words"}`} {
		require.Equal(t, 400, w.do(w.token, "POST", "me/memory/recall", body).status, body)
	}
}

func TestRecall_OneItemOnce(t *testing.T) {
	w := newWorld(t)
	text := "# One\napple\n# Two\napple apple\n# Three\napple"
	w.remember(map[string]any{"text": text})
	w.catchUp()
	require.Equal(t, []string{text}, recalled(t, w.post("me/memory/recall", map[string]any{"q": "apple"})))
}

func TestPatch_NewVersion(t *testing.T) {
	w := newWorld(t)
	m := w.remember(map[string]any{"text": "old", "subject": "s", "tags": []string{"a"}, "expires": "2030-01-01T00:00:00Z"})
	at := "me/memory/" + m["id"].(string)
	got := w.do(w.token, "PATCH", at, `{"text":"new","tags":["b","c"],"expires":"","base":1}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	n := got.json(t)
	require.Equal(t, "new", n["text"])
	require.Equal(t, []any{"b", "c"}, n["tags"])
	require.Nil(t, n["expires"])
	require.EqualValues(t, 2, n["version"])
	for _, k := range []string{"id", "at", "author", "kind", "subject"} {
		require.Equal(t, m[k], n[k], k)
	}
	require.Equal(t, "version_conflict", w.do(w.token, "PATCH", at, `{"text":"x","base":1}`).said(t))
	for _, body := range []string{`{"base":2}`, `{"text":"x"}`, `{"text":"","base":2}`, `{"source":"x","base":2}`} {
		require.Equal(t, 400, w.do(w.token, "PATCH", at, body).status, body)
	}
	got = w.do(w.token, "PATCH", at, `{"kind":"other","base":2}`)
	require.Equal(t, "new", got.json(t)["text"])
	require.Equal(t, "other", got.json(t)["kind"])
	require.Equal(t, []any{"b", "c"}, got.json(t)["tags"])
}

func TestForget_LeavesNoVersion(t *testing.T) {
	w := newWorld(t)
	w.huginn()
	m := w.remember(map[string]any{"text": "a secret apple"})
	id := m["id"].(string)
	require.Equal(t, 200, w.do(w.token, "PATCH", "me/memory/"+id, `{"text":"a changed apple","base":1}`).status)
	w.catchUp()
	file := w.search(w.token, "me", map[string]any{"q": "apple"}).Hits[0].File
	require.NotEmpty(t, w.mem.under("/v/"+file))
	require.Equal(t, 204, w.do(w.token, "DELETE", "me/memory/"+id, "").status)
	require.Empty(t, w.mem.under("/v/"+file), "no version is left in the store")
	require.Equal(t, 404, w.do(w.token, "GET", "me/memory/"+id, "").status)
	require.Equal(t, 404, w.do(w.token, "DELETE", "me/memory/"+id, "").status)
	require.Empty(t, w.search(w.token, "me", map[string]any{"q": "apple"}).Hits, "also before the index follows")
	w.catchUp()
	require.Empty(t, recalled(t, w.post("me/memory/recall", map[string]any{"q": "apple"})))
}

func TestMemories_AreListedInPages(t *testing.T) {
	w := newWorld(t)
	clk := w.h.Gate.Clock.(*testkit.FakeClock)
	var want []string
	for i := range 7 {
		if i%2 == 0 {
			clk.Add(time.Minute) // some are of one moment
		}
		kind := "a"
		if i == 3 {
			kind = "b"
		}
		want = append(want, w.remember(map[string]any{"text": "t", "kind": kind, "subject": "s" + fmt.Sprint(i%2)})["id"].(string))
	}
	page := func(query string) ([]string, string) {
		got := w.do(w.token, "GET", "me/memory?"+query, "")
		require.Equal(t, 200, got.status, "%s", got.body)
		var out []string
		for _, i := range got.json(t)["items"].([]any) {
			require.NotContains(t, i, "text")
			out = append(out, i.(map[string]any)["id"].(string))
		}
		next, _ := got.json(t)["next_after"].(string)
		return out, next
	}
	var all []string
	for after := ""; ; {
		got, next := page("limit=3&after=" + after)
		all = append(all, got...)
		if after = next; after == "" {
			break
		}
	}
	require.ElementsMatch(t, want, all)
	require.Equal(t, want[6], all[0], "the newest first")
	require.Equal(t, want[0], all[slices.Index(all, want[0])])
	got, _ := page("kind=b")
	require.Equal(t, want[3:4], got)
	got, _ = page("subject=s1")
	require.Len(t, got, 3)
	require.Equal(t, 400, w.do(w.token, "GET", "me/memory?after=nonsense", "").status)
}

// With the object store down every route of the service says so and nothing else, and is well again with it.
func TestObjectStoreDown_EverythingSaysSo(t *testing.T) {
	w := newWorld(t)
	w.write(w.user, "me", "a.md", "apple")
	id := w.remember(map[string]any{"text": "apple"})["id"].(string)
	col := w.collection("c", 1, "l2")
	table := w.create("t.db", "CREATE TABLE t(a)")
	w.catchUp()
	w.mem.meets(func(string, string) error { return errAway })
	for _, c := range [][3]string{{"POST", "search", `{"q":"apple"}`}, {"POST", "memory", `{"text":"x"}`}, {"GET", "memory", ""}, {"GET", "memory/" + id, ""},
		{"POST", "memory/recall", `{"q":"apple"}`}, {"PATCH", "memory/" + id, `{"text":"x","base":1}`}, {"DELETE", "memory/" + id, ""},
		{"GET", "collections", ""}, {"POST", "collections/" + col + "/items", `{"items":[{"id":"a","vector":[1]}]}`},
		{"POST", "collections/" + col + "/query", `{"vector":[1],"k":1}`}, {"POST", "sql/query", `{"file":"` + table + `","sql":"SELECT 1"}`}} {
		got := w.do(w.token, c[0], "me/"+c[1], c[2])
		require.Equal(t, 503, got.status, "%v %s", c, got.body)
		require.Equal(t, "store_unavailable", got.said(t))
	}
	w.mem.meets(nil)
	require.Len(t, w.search(w.token, "me", map[string]any{"q": "apple"}).Hits, 2)
}

// Without the key service a space that is held open goes on, and one that is not says why it cannot.
func TestKeyServiceDown(t *testing.T) {
	w := newWorld(t)
	w.write(w.user, "me", "a.md", "apple")
	w.catchUp()
	other := ids.New("spc")
	w.shared[other] = domain.SharedSpace{ID: other, Name: "s", Everyone: true}
	w.make(other)
	w.keys.mu.Lock()
	w.keys.down = true
	w.keys.mu.Unlock()
	require.Len(t, w.search(w.token, "me", map[string]any{"q": "apple"}).Hits, 1)
	got := w.do(w.token, "GET", other+"/collections", "")
	require.Equal(t, 503, got.status, "%s", got.body)
	require.Equal(t, "key_service_unavailable", got.said(t))
}

// Before the vectors are made a search by meaning is told so, and a mixed one goes on and says what is missing.
func TestSearch_ByMeaning_BeforeTheVectors(t *testing.T) {
	w := newWorld(t)
	w.huginn()
	w.write(w.user, "me", "a.md", "apple")
	asked := map[string]any{"q": "apple", "mode": "meaning"}
	a := w.post("me/search", asked)
	require.Equal(t, 409, a.status, "%s", a.body)
	require.Equal(t, "embed_unavailable not_ready", a.said(t))
	mixed := w.search(w.token, "me", map[string]any{"q": "apple"})
	require.False(t, mixed.Meaning)
	w.catchUp()
	require.NotEmpty(t, w.search(w.token, "me", asked).Hits)
}

// Where there is nothing to make vectors of, a search by meaning finds nothing and is not told to wait.
func TestSearch_ByMeaning_NothingToMake(t *testing.T) {
	asked := map[string]any{"q": "apple", "mode": "meaning"}
	t.Run("a space without a text", func(t *testing.T) {
		w := newWorld(t)
		w.huginn()
		w.write(w.user, "me", "a.png", "apple")
		require.Empty(t, w.search(w.token, "me", asked).Hits)
		w.catchUp()
		require.Empty(t, w.search(w.token, "me", asked).Hits)
	})
	t.Run("only empty texts", func(t *testing.T) {
		w := newWorld(t)
		w.huginn()
		w.write(w.user, "me", "a.md", "")
		w.write(w.user, "me", "b.txt", "")
		require.Equal(t, "embed_unavailable not_ready", w.post("me/search", asked).said(t), "the index has not looked")
		w.catchUp()
		require.Empty(t, w.search(w.token, "me", asked).Hits)
	})
}

// A name that was changed before the first vector was made is told as changed, not as something to wait for.
func TestSearch_ByMeaning_NameChangedBeforeTheVectors(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
	w.write(w.user, "me", "a.md", "apple")
	w.catchUp()
	asked := map[string]any{"q": "apple", "mode": "meaning"}
	require.Equal(t, "embed_unavailable not_ready", w.post("me/search", asked).said(t))
	h.Set(func(h *embedtest.Huginn) { h.Status, h.Name = 0, "other" })
	require.Equal(t, "embed_unavailable changed", w.post("me/search", asked).said(t))
}

// While an index is built anew over several commits it holds only a part of the space, so a search says that it reflects
// no commit, not the one of the index before.
func TestSearch_IndexBuiltAnewNamesNoCommit(t *testing.T) {
	w := newWorld(t)
	big := strings.Repeat("apple pie ", (search.MaxText-64)/10)
	var files []string
	for i := range 3 {
		files = append(files, w.write(w.user, "me", fmt.Sprintf("%d.md", i), big))
	}
	w.catchUp()
	require.NotZero(t, w.search(w.token, "me", map[string]any{"q": "apple", "mode": "words"}).Commit)

	require.NoError(t, w.h.Gate.Reindex(t.Context(), credential.Caller{Kind: credential.User, User: w.user}, search.ReindexAll, ""))
	w.write(w.user, "me", "small.md", "pear")
	w.mem.meets(func(_, key string) error {
		if strings.Contains(key, files[2]) {
			return errors.New("away")
		}
		return nil
	})
	i := w.indexer()
	for _, m := range w.queue.Sent("odin.muninn.space.changed") {
		_ = i.Changed(t.Context(), m.Message)
	}
	_ = i.Look(t.Context())
	w.mem.meets(nil)
	got := w.search(w.token, "me", map[string]any{"q": "apple", "mode": "words"})
	require.NotContains(t, got.files(), files[2], "the index holds only a part")
	require.Zero(t, got.Commit)
}

// After a call that failed Huginn is left alone for a moment: the searches that follow do not wait for it each.
func TestSearch_LeavesHuginnAloneAfterAFailedCall(t *testing.T) {
	w := newWorld(t)
	h := w.huginn()
	car := w.write(w.user, "me", "a.md", "the automobile is red")
	w.catchUp()
	h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
	h.Calls()
	require.Equal(t, []string{car}, w.search(w.token, "me", map[string]any{"q": "automobile"}).files())
	require.NotEmpty(t, h.Calls())

	got := w.search(w.token, "me", map[string]any{"q": "automobile"})
	require.Equal(t, []string{car}, got.files())
	require.False(t, got.Meaning)
	require.Equal(t, "store_unavailable away", w.post("me/search", map[string]any{"q": "automobile", "mode": "meaning"}).said(t))
	require.Empty(t, h.Calls())

	h.Set(func(h *embedtest.Huginn) { h.Status = 0 })
	w.h.Gate.Clock.(*testkit.FakeClock).Add(callPause)
	require.True(t, w.search(w.token, "me", map[string]any{"q": "automobile"}).Meaning)
}
