//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/muninn/internal/index"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// The statements of the orders to build anew, and of the renewal of templates, against a real rqlite.
func TestReindex_Statements(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	tenant := envOf(s.env, "ODIN_TENANT_ID")
	store := rqstore.New(s.db, tenant)
	table, ctx := store.Reindex(), t.Context()
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	first := domain.Order{Kind: "meaning", Name: "one", By: "user:usr_x", Number: at.UnixMilli(), At: at}
	_, started, err := table.Start(ctx, first)
	require.NoError(t, err)
	require.True(t, started)
	require.NoError(t, table.Follow(ctx, "meaning", first.Number, "usr_a", 0, "", at))
	require.NoError(t, table.Follow(ctx, "meaning", first.Number, "usr_a", 1, "key", at))
	second := domain.Order{Kind: "meaning", Name: "two", By: "key:key_x", Number: first.Number + 1, At: at.Add(time.Millisecond)}
	was, started, err := table.Start(ctx, second)
	require.NoError(t, err)
	require.False(t, started)
	require.Equal(t, []any{"one", "user:usr_x", 1}, []any{was.Name, was.By, was.Followed})
	done, err := table.Followed(ctx, "meaning", first.Number)
	require.NoError(t, err)
	require.True(t, done["usr_a"])
	other := rqstore.New(s.db, ids.New("tnt")).Reindex()
	orders, err := other.Orders(ctx)
	require.NoError(t, err)
	require.Empty(t, orders)

	require.NoError(t, table.Finish(ctx, "meaning", first.Number, at))
	_, started, err = table.Start(ctx, second)
	require.NoError(t, err)
	require.True(t, started)
	orders, err = table.Orders(ctx)
	require.NoError(t, err)
	require.Equal(t, []any{second.Number, false, 0}, []any{orders[0].Number, orders[0].Done, orders[0].Followed})
	done, err = table.Followed(ctx, "meaning", second.Number)
	require.NoError(t, err)
	require.Empty(t, done)

	row := domain.Rebuilt{Owner: "usr_a", File: "fil_a", State: domain.RebuildSwitching, Base: 2, First: 7}
	require.NoError(t, table.Note(ctx, second.Number, row, at))
	rows, err := table.Collections(ctx, second.Number, "usr_a")
	require.NoError(t, err)
	require.Equal(t, map[string]domain.Rebuilt{"fil_a": row}, rows)

	// A row that waits keeps what is missing; the rows of a space that is gone and of an older order go.
	room := domain.Rebuilt{Owner: "usr_b", File: "fil_b", State: domain.RebuildWaiting, Reason: "space_full", Missing: 5 << 30}
	require.NoError(t, table.Note(ctx, second.Number, room, at))
	rows, err = table.Collections(ctx, second.Number, "usr_b")
	require.NoError(t, err)
	require.Equal(t, map[string]domain.Rebuilt{"fil_b": room}, rows)
	require.NoError(t, table.Forget(ctx, "usr_b"))
	rows, err = table.Collections(ctx, second.Number, "usr_b")
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, table.Finish(ctx, "meaning", second.Number+1, at))
	rows, err = table.Collections(ctx, second.Number, "usr_a")
	require.NoError(t, err)
	require.Len(t, rows, 1, "a running order keeps its rows")
	require.NoError(t, table.Finish(ctx, "meaning", second.Number, at))

	templates := store.Templates()
	id := ids.New("tpl")
	steps := []domain.Step{{Step: domain.StepCollection, Path: "c", Embed: true, EmbedName: "one", Dimension: 4, Distance: "cosine"}}
	require.NoError(t, templates.Insert(ctx, domain.Template{ID: id, Name: "with vectors " + id, For: "user", Version: 1, CreatedAt: at, UpdatedAt: at,
		Versions: []domain.TemplateVersion{{Version: 1, State: domain.VersionActive, MadeBy: "usr_x", MadeAt: at, ActivatedAt: at, Steps: steps}}}))
	for range 2 {
		again, broken, err := templates.Renew(ctx, "two", 8, at)
		require.NoError(t, err)
		require.Empty(t, append(again, broken...))
	}
	got, err := templates.Steps(ctx, domain.TemplateRef{ID: id, Version: 1})
	require.NoError(t, err)
	require.Equal(t, []any{"two", 8}, []any{got[0].EmbedName, got[0].Dimension})
}

// The whole way against the real stores, on tables that 0.4.0 made: an order, parts, a stop of the program, a new start,
// the switch, and the name changed once more. The data service of this build reads what was switched.
func TestReindex_TheWholeWay(t *testing.T) {
	old := os.Getenv("MUNINN_OLD_PROGRAM")
	if old == "" {
		t.Skip("NOT RUN: MUNINN_OLD_PROGRAM names no program of the release before")
	}
	migrateFirst = func(t *testing.T, s *setup) {
		cmd := exec.Command(old, Migrate)
		cmd.Env = s.env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	defer func() { migrateFirst = nil }()
	s, ask, _ := dataSetup(t)
	ctx := t.Context()
	stack := testkit.Stack(t)
	stack.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	require.NoError(t, stack.Queue().EnsureStreams(ctx, product))
	store := stack.Cache()
	clean := []string{cache.Key(product, "embed", "queue"), cache.Key(product, "index", "full", s.user)}
	for _, a := range []string{"muninn.reindex.held", "muninn.template.renew", "muninn.embed.changed." + s.user} {
		clean = append(clean, cache.Key(product, "alert", a))
	}
	t.Cleanup(func() {
		for _, k := range clean {
			require.NoError(t, store.Del(context.Background(), k))
		}
	})
	start(t, s, "data")
	send := func(want int, method, path, body string) map[string]any {
		t.Helper()
		status, answer, err := ask(method, path, body, nil)
		require.NoError(t, err)
		require.Equal(t, want, status, answer)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(answer), &out))
		return out
	}
	// The user's space is made by the service.
	send(201, "POST", "collections", `{"path":"own","dimension":2,"distance":"l2"}`)

	h := embedtest.New(t)
	h.Name = "one"
	var running []*program
	// worker is a fresh copy of the service index: nothing of the one before is left in it.
	worker := func() *index.Worker {
		b, err := readBoot(func(name string) string { return envOf(s.env, name) }, "index")
		require.NoError(t, err)
		p := &program{service: "index", boot: b}
		t.Cleanup(p.close)
		require.NoError(t, p.open())
		require.NoError(t, p.settings.Start(ctx, p.cache, p.queue))
		require.Eventually(t, p.settings.Ready, 30*time.Second, 20*time.Millisecond)
		gate, keys := p.gate(nil)
		t.Cleanup(keys.Close)
		p.keys, p.spaces = keys, gate.Spaces
		running = append(running, p)
		w := p.worker()
		w.Embed = h.Client()
		return w
	}
	first := worker()
	table := rqstore.New(s.db, stack.Tenant).Reindex()
	id, err := space.NewID(stack.Tenant, s.user)
	require.NoError(t, err)
	head, err := space.ReadHeader(ctx, first.Spaces.Objects, id)
	require.NoError(t, err)
	sp := first.Spaces.Space(id, head)
	var items []vec.Item
	var texts []string
	for i := range 200 {
		texts = append(texts, fmt.Sprintf("item %d", i))
	}
	got, err := h.Client().Embed(ctx, embed.Collection, texts)
	require.NoError(t, err)
	for i := range texts {
		items = append(items, vec.Item{ID: fmt.Sprintf("i%d", i), Vector: got.List[i], Text: &texts[i], Tags: "{}"})
	}
	file, err := vec.Build(ctx, items, nil)
	require.NoError(t, err)
	defer file.Close()
	what := vec.New(got.Dimension, "cosine", time.Now().Add(-time.Hour)).Embedding("one")
	described, err := what.Encode()
	require.NoError(t, err)
	_, _, err = sp.Commit(ctx, space.Muninn, []space.Change{
		{Op: domain.OpPut, Path: vec.DescriptionPath("made"), Kind: domain.KindVectors, Body: bytes.NewReader(described), Size: int64(len(described))},
		{Op: domain.OpPut, Path: vec.SegmentPath("made", 1, len(items), 0), Kind: domain.KindVectors, Body: file.Reader(), Size: file.Size()},
	}, space.InCollections)
	require.NoError(t, err)

	order := func(name string) int64 {
		at := time.Now()
		_, started, err := table.Start(ctx, domain.Order{Kind: "meaning", Name: name, By: "user:" + s.user, Number: at.UnixMilli(), At: at.UTC()})
		require.NoError(t, err)
		require.True(t, started)
		h.Set(func(h *embedtest.Huginn) { h.Name = name })
		h.Calls()
		return at.UnixMilli()
	}
	// finish runs the worker until the order is done and says how often each item was sent.
	sent := map[string]int{}
	count := func() {
		for _, c := range h.Calls() {
			for _, text := range c.Texts {
				if strings.HasPrefix(text, "item ") {
					sent[text]++
				}
			}
		}
	}
	finish := func(w *index.Worker) {
		require.Eventually(t, func() bool {
			require.NoError(t, w.Reindex(ctx))
			all, err := table.Orders(ctx)
			require.NoError(t, err)
			return all[0].Done
		}, 2*time.Minute, time.Second)
		count()
	}

	order("two")
	var calls atomic.Int32
	h.Set(func(h *embedtest.Huginn) {
		h.Meet = func(in []string) {
			// After two parts Huginn is away.
			if len(in) > 1 && calls.Add(1) == 3 {
				h.Set(func(h *embedtest.Huginn) { h.Status = 503 })
			}
		}
	})
	require.NoError(t, first.Reindex(ctx))
	all, err := table.Orders(ctx)
	require.NoError(t, err)
	require.False(t, all[0].Done)
	require.Equal(t, "embedding", all[0].Held)
	require.EqualValues(t, 200, all[0].Items)
	// The program stops here. What was refused with 503 was not answered and is not counted.
	h.Calls()
	h.Set(func(h *embedtest.Huginn) { h.Status, h.Meet = 0, nil })
	finish(worker())
	require.Len(t, sent, 200-2*64, "the two parts that were kept are not sent again")

	ids := func(text string, k int) []string {
		vector, err := h.Client().Embed(ctx, embed.Query, []string{text})
		require.NoError(t, err)
		numbers := make([]float32, vector.Dimension)
		require.NoError(t, binary.Read(bytes.NewReader(vector.List[0]), binary.LittleEndian, numbers))
		body, err := json.Marshal(map[string]any{"vector": numbers, "k": k})
		require.NoError(t, err)
		var out []string
		for _, i := range send(200, "POST", "collections/"+what.ID+"/query", string(body))["items"].([]any) {
			out = append(out, i.(map[string]any)["id"].(string))
		}
		return out
	}
	require.Contains(t, ids("item 7", 10), "i7")
	require.EqualValues(t, 200, send(200, "GET", "collections/"+what.ID, "")["items"])

	number := order("three")
	clear(sent)
	h.Set(func(h *embedtest.Huginn) { h.Refuse = "item 150" })
	finish(worker())
	h.Set(func(h *embedtest.Huginn) { h.Refuse = "" })
	require.Len(t, sent, 200)
	require.NotContains(t, ids("item 150", 100), "i150")
	require.EqualValues(t, 200, send(200, "GET", "collections/"+what.ID, "")["items"])
	failed, err := table.Failed(ctx, "meaning", number)
	require.NoError(t, err)
	require.Len(t, failed, 1)
	require.Equal(t, []string{s.user, "text_not_taken"}, []string{failed[0].Owner, failed[0].Reason})
	require.NotEmpty(t, failed[0].Item)
	st, err := worker().Spaces.Space(id, head).State(ctx)
	require.NoError(t, err)
	for _, f := range st.Files {
		require.NotContains(t, f.Path, index.RebuildDir)
	}
}
