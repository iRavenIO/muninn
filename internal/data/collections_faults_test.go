package data

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/stretchr/testify/require"
)

var errAway = errs.New("store_unavailable", map[string]any{"store": "object"})

// whole checks that the state names no object that is not in the store, and the store holds none that is not named.
func (w *world) whole() {
	w.t.Helper()
	files := w.do(w.token, "GET", "me/files?limit=200", "")
	require.Equal(w.t, 200, files.status, "%s", files.body)
	list := files.json(w.t)["files"].([]any)
	for _, f := range list {
		f := f.(map[string]any)
		got := w.do(w.token, "GET", "me/files/"+f["id"].(string), "")
		require.Equal(w.t, 200, got.status)
		require.EqualValues(w.t, f["size"], len(got.body))
	}
	require.Len(w.t, w.mem.under("/v/"), len(list), "an object that nothing names")
}

// Whatever request to the store fails while items are written, deleted or a collection is made, all of it is there
// afterwards or nothing.
func TestCollections_AFaultAtEveryStep(t *testing.T) {
	near := map[string]any{"vector": []float32{0}, "k": 100}
	for name, c := range map[string]struct {
		do            func(w *world, id string) answer
		before, after []string
	}{
		"put": {func(w *world, id string) answer { return w.add(id, items(2, 3)...) }, []string{"0", "1", "2"}, []string{"0", "1", "2", "3", "4"}},
		"delete": {func(w *world, id string) answer { return w.remove(id, map[string]any{"ids": []string{"0", "2"}}) },
			[]string{"0", "1", "2"}, []string{"1"}},
		"delete by a filter": {func(w *world, id string) answer {
			return w.remove(id, map[string]any{"filter": map[string]any{"n": 1}})
		}, []string{"0", "1", "2"}, []string{"0", "2"}},
	} {
		t.Run(name, func(t *testing.T) {
			ended := false
			for step := 0; !ended; step++ {
				require.Less(t, step, 200)
				w := newWorld(t)
				id := w.collection("c", 1, "l2")
				w.added(id, items(0, 3)...)
				w.h.known.Forget() // so that the segments are read again too
				n := 0
				w.mem.meets(func(string, string) error {
					if n++; n == step+1 {
						return errAway
					}
					return nil
				})
				got := c.do(w, id)
				ended = n <= step // it was over before the fault came
				w.mem.meets(nil)
				have := names(w.nearest(id, near))
				if got.status == 200 {
					require.Equal(t, c.after, have, "step %d", step)
				} else {
					require.Equal(t, 503, got.status, "step %d: %s", step, got.body)
					require.Equal(t, c.before, have, "step %d", step)
				}
				require.Zero(t, w.h.room.used()+w.h.bodies.used())
				w.whole()
				// And it goes on.
				w.added(id, items(5, 1)...)
			}
		})
	}
}

// A collection of more files than one commit can hold goes with its first commit, whatever fails after it. What is
// left is finished by a repeat, and by a new collection at the same place.
func TestCollection_ManyFiles_IsGoneAtOnce(t *testing.T) {
	near := map[string]any{"vector": []float32{0}, "k": 1}
	for _, how := range []string{"nothing fails", "a repeat", "a new one"} {
		t.Run(how, func(t *testing.T) {
			w := newWorld(t)
			w.put("plain.txt", "x")
			id := w.collection("large", 1, "l2")
			for n := range 250 {
				w.added(id, items(n, 1)...)
			}
			require.Len(t, w.nearest(id, near), 1)
			logs := 0
			if how != "nothing fails" {
				w.mem.meets(func(op, key string) error {
					if op == "put" && strings.Contains(key, "/log/") {
						if logs++; logs > 1 {
							return errAway
						}
					}
					return nil
				})
			}
			got := w.do(w.token, "DELETE", collections+"/"+id, "")
			w.mem.meets(nil)
			require.Equal(t, "file_not_found", w.post(collections+"/"+id+"/query", near).said(t))
			require.Equal(t, "file_not_found", w.add(id, items(0, 1)...).said(t))
			require.Empty(t, w.do(w.token, "GET", collections, "").json(t)["collections"])
			switch how {
			case "nothing fails":
				require.Equal(t, 200, got.status, "%s", got.body)
			case "a repeat":
				require.Equal(t, 503, got.status)
				require.Greater(t, len(w.mem.under("/v/")), 100)
				require.Equal(t, 200, w.do(w.token, "DELETE", collections+"/"+id, "").status)
			case "a new one":
				require.Equal(t, 503, got.status)
				again := w.collection("large", 1, "l2")
				require.Zero(t, w.holds(again), "nothing of the old one is in it")
				require.Equal(t, 200, w.do(w.token, "DELETE", collections+"/"+again, "").status)
			}
			require.Len(t, w.mem.under("/v/"), 1)
			w.whole()
			require.Empty(t, w.do(w.token, "GET", "me/files?trash=1", "").json(t)["files"])
		})
	}
}

// Writers of one collection, and one who deletes it in between: every write that was told as done is there in full,
// and no segment outlives its collection.
func TestItems_WritersAtOnce(t *testing.T) {
	w := newWorld(t)
	id := w.collection("busy", 1, "l2")
	post := func(items []thing) (answer, error) {
		b, err := json.Marshal(map[string]any{"items": items})
		if err != nil {
			return answer{}, err
		}
		for {
			got := w.do(w.token, "POST", collections+"/"+id+"/items", string(b))
			if got.status != http.StatusTooManyRequests {
				return got, nil
			}
		}
	}
	var all sync.WaitGroup
	for n := range 12 {
		all.Go(func() {
			// All write one common item too.
			got, err := post(append(items(100*(n+1), 3), thing{ID: "common", Vector: []float32{float32(n)}}))
			if err != nil || got.status != 200 {
				t.Errorf("%v %s", err, got.body)
			}
		})
	}
	all.Wait()
	require.Equal(t, 12*3+1, w.holds(id))
	seen := names(w.nearest(id, map[string]any{"vector": []float32{0}, "k": 100}))
	require.Len(t, seen, 12*3+1)
	numbers := map[string]bool{}
	for _, f := range w.do(w.token, "GET", "me/files?prefix=busy.vec/seg-&limit=200", "").json(t)["files"].([]any) {
		number, _, _ := strings.Cut(strings.TrimPrefix(f.(map[string]any)["path"].(string), "busy.vec/seg-"), "-")
		require.False(t, numbers[number], "two segments of one number have no order")
		numbers[number] = true
	}
	require.Len(t, numbers, 12)

	var gone atomic.Int64
	for n := range 8 {
		all.Go(func() {
			if n == 4 {
				for {
					if got := w.do(w.token, "DELETE", collections+"/"+id, ""); got.status != http.StatusTooManyRequests {
						if got.status != 200 {
							t.Errorf("%s", got.body)
						}
						return
					}
				}
			}
			got, err := post(items(1000*n, 2))
			if err != nil || got.status != 200 && got.status != 404 {
				t.Errorf("%v %s", err, got.body)
			}
			if got.status == 404 {
				gone.Add(1)
			}
		})
	}
	all.Wait()
	t.Logf("%d of 7 writers came too late", gone.Load())
	require.Empty(t, w.do(w.token, "GET", "me/files", "").json(t)["files"])
	require.Empty(t, w.mem.under("/v/"))
}

func TestCollections_IdempotencyKey(t *testing.T) {
	w := newWorld(t)
	body := `{"path":"private/path","dimension":1,"distance":"l2"}`
	first := w.do(w.token, "POST", collections, body, "Idempotency-Key", "make")
	again := w.do(w.token, "POST", collections, body, "Idempotency-Key", "make")
	require.Equal(t, 201, first.status, "%s", first.body)
	require.Equal(t, 201, again.status)
	require.JSONEq(t, string(first.body), string(again.body))
	require.Equal(t, "idempotency_conflict", w.do(w.token, "POST", collections, `{"path":"b","dimension":1}`, "Idempotency-Key", "make").said(t))
	id := first.json(t)["id"].(string)

	send := func(key, body string) answer {
		return w.do(w.token, "POST", collections+"/"+id+"/items", body, "Idempotency-Key", key)
	}
	one := `{"items":[{"id":"a","vector":[1]},{"id":"b","vector":[2]}]}`
	first = send("k", one)
	require.Equal(t, 200, first.status, "%s", first.body)
	w.removed(id, 1, map[string]any{"ids": []string{"a"}})
	// Also when there is no room any more for what it asks.
	most := w.h.MaxItems
	w.h.MaxItems = func() int64 { return 1 }
	again = send("k", one)
	w.h.MaxItems = most
	require.Equal(t, 200, again.status, "%s", again.body)
	require.JSONEq(t, string(first.body), string(again.body))
	require.Equal(t, 1, w.holds(id), "a repeat does not write what was deleted since")
	require.Equal(t, "idempotency_conflict", send("k", `{"items":[{"id":"a","vector":[1]}]}`).said(t))
	require.Equal(t, "invalid_request", send("a b", one).said(t))
	require.Equal(t, "invalid_request", send(strings.Repeat("k", 129), one).said(t))
	// At once, too: one of them writes.
	var all sync.WaitGroup
	got := make([]answer, 4)
	for i := range got {
		all.Go(func() { got[i] = send("together", `{"items":[{"id":"c","vector":[3]}]}`) })
	}
	before := len(w.mem.under("/log/"))
	all.Wait()
	for _, a := range got {
		require.Equal(t, 200, a.status, "%s", a.body)
		require.JSONEq(t, string(got[0].body), string(a.body))
	}
	require.LessOrEqual(t, len(w.mem.under("/log/")), before+1)

	gone := w.do(w.token, "DELETE", collections+"/"+id+"/items", `{"ids":["b"]}`, "Idempotency-Key", "gone")
	require.JSONEq(t, string(gone.body), string(w.do(w.token, "DELETE", collections+"/"+id+"/items", `{"ids":["b"]}`, "Idempotency-Key", "gone").body))
	require.EqualValues(t, 1, gone.json(t)["deleted"])
}

func TestCollections_Limits(t *testing.T) {
	w := newWorld(t)
	w.h.maxCollections, w.h.maxSegments = 2, 3
	id := w.collection("a", 1, "l2")
	w.collection("b", 1, "l2")
	got := w.post(collections, map[string]any{"path": "c", "dimension": 1})
	require.Equal(t, 413, got.status)
	require.Equal(t, "space_full collections", got.said(t))
	for n := range 3 {
		w.added(id, items(n, 1)...)
	}
	got = w.add(id, items(9, 1)...)
	require.Equal(t, 413, got.status)
	require.Equal(t, "segments_full", got.said(t))
	// A deletion that finds no room gets in with the same key when a merge has made some.
	w.h.maxSegments = 3 - moreMarks
	remove := func() answer {
		return w.do(w.token, "DELETE", collections+"/"+id+"/items", `{"ids":["none"]}`, "Idempotency-Key", "late")
	}
	require.Equal(t, "store_unavailable segments_full", remove().said(t))
	w.h.maxSegments = 3
	require.Equal(t, 200, remove().status)
	// What is there can still be deleted.
	w.removed(id, 1, map[string]any{"ids": []string{"0"}})
	require.Equal(t, 2, w.holds(id))
	require.Equal(t, 200, w.do(w.token, "DELETE", collections+"/"+id, "").status)
	w.collection("c", 1, "l2")

	// Vectors count toward the size of the space like any file.
	w = newWorld(t)
	id = w.collection("a", 1000, "l2")
	w.bytes = 300 << 10
	big := func(from int) []thing {
		var out []thing
		for n := from; n < from+30; n++ {
			out = append(out, thing{ID: fmt.Sprint(n), Vector: make([]float32, 1000)})
		}
		return out
	}
	w.added(id, big(0)...)
	numbers := w.do(w.token, "GET", "me", "").json(t)
	require.Greater(t, numbers["bytes"], 120_000.0)
	w.added(id, big(30)...)
	got = w.add(id, big(60)...)
	require.Equal(t, 413, got.status)
	require.Equal(t, "space_full", got.said(t))
	require.Equal(t, 60, w.holds(id))
	w.whole()
}

// Nothing of an item or a query is told to anybody but in the answer that asks for it.
func TestCollections_LogsAndEventsSayNothing(t *testing.T) {
	var b bytes.Buffer
	logx.Setup(&b, "data", true)
	defer logx.Setup(os.Stdout, "", false)
	w := newWorld(t)
	id := w.collection("secretpath", 1, "l2")
	item := `{"id":"secretid","vector":[0.123456],"text":"secrettext","tags":{"secretkey":"secretvalue"}}`
	path := collections + "/" + id
	require.Equal(t, 200, w.do(w.token, "POST", path+"/items", `{"items":[`+item+`]}`).status)
	require.Equal(t, 200, w.do(w.token, "POST", path+"/query", `{"vector":[0.123456],"k":1,"filter":{"secretkey":"secretvalue"}}`).status)
	for _, a := range []answer{
		w.do(w.token, "POST", path+"/items", `{"items":[`+item+`,`+item+`]}`),
		w.do(w.token, "POST", path+"/items", `{"items":[{"id":"secretid","vector":[0.123456,1]}]}`),
		w.do(w.token, "POST", path+"/items", `{"items":[{"id":"secretid","vector":["secretvalue"]}]}`),
		w.do(w.token, "POST", path+"/items", `{"items":[{"id":"secretid","vector":[1],"tags":{"secretkey":["secretvalue"]}}]}`),
		w.do(w.token, "POST", path+"/items", `{"items":[{"id":"secretid","vector":[1],"tags":{"secretkey":1,"secretkey":2}}]}`),
		w.do(w.token, "POST", path+"/items", `{"items":[{"id":"secretid\n","vector":[1]}]}`),
		w.do(w.token, "POST", path+"/items", `{"items":[{"id":"secretid","vector":[1],"text":"secrettext`),
		w.do(w.token, "POST", path+"/query", `{"vector":[1],"k":1,"filter":{"secretkey":{"secretvalue":1}}}`),
		w.do(w.token, "DELETE", path+"/items", `{"ids":["secretid","secretid\u0000"]}`),
		w.do(w.token, "DELETE", path+"/items", `{"filter":{"secretkey":null}}`),
		w.do(w.token, "POST", collections, `{"path":"secretpath","dimension":1}`),
	} {
		require.GreaterOrEqual(t, a.status, 400)
		require.NotContains(t, string(a.body), "secret")
		require.NotContains(t, string(a.body), "0.123")
	}
	require.Equal(t, 200, w.do(w.token, "DELETE", path+"/items", `{"filter":{"secretkey":"secretvalue"}}`).status)
	// A segment that is not what it was: said in the log, by ids alone.
	w.put("secretpath.vec/seg-000000000009-1-0.db", "secretvalue")
	got := w.do(w.token, "POST", path+"/query", `{"vector":[1],"k":1}`)
	require.Equal(t, 500, got.status)
	require.Equal(t, "internal_error", got.said(t))
	require.Contains(t, b.String(), "muninn.collection.broken")
	require.NotContains(t, b.String(), "secret")
	require.NotContains(t, b.String(), "0.123")

	for _, m := range w.queue.Sent("") {
		all, err := json.Marshal(m)
		require.NoError(t, err)
		require.NotContains(t, string(all), "secret")
	}
	feed := w.do(w.token, "GET", "me/changes?after=0", "")
	require.Equal(t, 200, feed.status)
	require.Contains(t, string(feed.body), "secretpath.vec/seg-000000000001-1-0.db", "the user is told which file came")
	for _, word := range []string{"secretid", "secrettext", "secretkey", "secretvalue"} {
		require.NotContains(t, string(feed.body), word)
	}
	for _, name := range w.mem.under("") {
		require.NotContains(t, name, "secret")
		require.NotContains(t, string(w.mem.objects[name]), "secret", "in clear text in the store")
	}
}

// What a request holds is counted before it is taken: its body before a byte is read, and segments before one is.
func TestCollections_MemoryIsCounted(t *testing.T) {
	w := newWorld(t)
	id := w.collection("counted", 1000, "l2")
	var list []thing
	for n := range 100 {
		list = append(list, thing{ID: fmt.Sprint(n), Vector: make([]float32, 1000)})
	}
	w.added(id, list...)
	size := int64(100 * 4000)
	var held []int64
	var mu sync.Mutex
	w.h.opened = func() {
		mu.Lock()
		defer mu.Unlock()
		held = append(held, w.h.room.used())
	}
	w.nearest(id, map[string]any{"vector": make([]float32, 1000), "k": 1})
	w.h.known.Forget()
	w.holds(id)
	w.h.known.Forget()
	w.added(id, list[:10]...)
	require.GreaterOrEqual(t, len(held), 3)
	for _, h := range held {
		require.Greater(t, h, size+8<<20, "a segment and its connection")
	}
	require.Zero(t, w.h.room.used())
	w.h.opened = nil

	// What is written is counted too, until the store has it.
	least := int64(-1)
	w.mem.meets(func(op, key string) error {
		if op == "put" && strings.Contains(key, "/v/") {
			least = w.h.room.used()
		}
		return nil
	})
	w.added(id, list[:10]...)
	w.mem.meets(nil)
	require.Greater(t, least, int64(8<<20), "a segment that is made and its connection")
	require.Zero(t, w.h.room.used())

	// A body that comes slowly counts from the start, and one that is too long is not read at all.
	from, to := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), "POST", w.base+root+collections+"/"+id+"/items", from)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.ContentLength = 20 << 20
	done := make(chan int, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		_ = res.Body.Close()
		done <- res.StatusCode
	}()
	_, err = to.Write([]byte("{"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return w.h.bodies.used() == 20<<20 }, time.Minute, time.Millisecond)
	require.Zero(t, w.h.room.used())
	require.NoError(t, to.CloseWithError(errors.New("gone")))
	<-done
	require.Eventually(t, func() bool { return w.h.bodies.used() == 0 }, time.Minute, time.Millisecond)

	long := func(method, path string, size int64) answer {
		req, err := http.NewRequestWithContext(t.Context(), method, w.base+root+collections+path, http.NoBody)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+w.token)
		req.Body, req.ContentLength = io.NopCloser(strings.NewReader("{")), size
		req.Header.Set("Expect", "100-continue") // the body is sent only to who asks for it
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return answer{res.StatusCode, b}
	}
	for path, most := range map[string]int64{"/" + id + "/items": 32 << 20, "/" + id + "/query": 512 << 10, "": 64 << 10} {
		got := long("POST", path, most+1)
		require.Equal(t, 400, got.status, path)
		require.JSONEq(t, fmt.Sprintf(`{"max_bytes":%d}`, most), details(t, got))
	}

	// With little memory a body is never more than all bodies may be, and a query still runs, alone.
	w.h.MemoryBytes = func() int64 { return 64 << 20 }
	require.JSONEq(t, `{"max_bytes":8388608}`, details(t, long("POST", "/"+id+"/items", 9<<20)))
	require.Len(t, w.nearest(id, map[string]any{"vector": make([]float32, 1000), "k": 100}), 100)
}

// Whoever has no access gets no memory for a body, and neither does a write to a collection that is not there.
func TestCollections_NoAccess_NoBody(t *testing.T) {
	w := newWorld(t)
	stranger := w.issuer.Token(t, nil)
	most := int64(0)
	w.mem.meets(func(string, string) error { most = max(most, w.h.bodies.used()); return nil })
	got := w.do(stranger, "POST", w.user+"/collections/col_01jgf4y8m1c5v7x9z2b4d6f8h0/items", strings.Repeat("x", 1<<20))
	require.Equal(t, 404, got.status)
	require.Zero(t, most)

	w.mem.meets(nil)
	w.collection("a", 1, "l2")
	// A body that is no JSON: who had read it would say so.
	for _, method := range []string{"POST", "DELETE"} {
		got = w.do(w.token, method, collections+"/col_01jgf4y8m1c5v7x9z2b4d6f8h0/items", strings.Repeat("x", 3<<20))
		require.Equal(t, 404, got.status, "%s", got.body)
		require.Equal(t, "file_not_found", got.said(t))
	}
}

// However a query ends, it holds nothing after, and what it had open is closed.
func TestCollections_NothingIsLeft(t *testing.T) {
	w := newWorld(t)
	id := w.collection("ends", 1, "l2")
	for n := range 12 {
		w.added(id, items(10*n, 10)...)
	}
	query := map[string]any{"vector": []float32{0}, "k": 5}
	idle := func() {
		t.Helper()
		require.Eventually(t, func() bool { return w.h.room.used()+w.h.bodies.used() == 0 && len(w.h.room.callers) == 0 }, time.Minute, time.Millisecond)
		// Who is let go has closed his files before.
		require.Zero(t, sqlbox.InUse(), "a file that is still open")
	}
	path := collections + "/" + id + "/query"
	idle()

	w.h.opened = func() { panic("secret words") }
	got := w.post(path, query)
	require.Equal(t, 500, got.status)
	require.NotContains(t, string(got.body), "secret")
	idle()

	ctx, leave := context.WithCancel(t.Context())
	w.h.opened = leave
	req, err := http.NewRequestWithContext(ctx, "POST", w.base+root+path, strings.NewReader(`{"vector":[0],"k":5}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+w.token)
	_, err = http.DefaultClient.Do(req)
	require.ErrorIs(t, err, context.Canceled)
	idle()

	// Its time is over before it is through.
	w.h.opened, w.h.within = nil, time.Nanosecond
	got = w.post(path, query)
	require.Equal(t, 503, got.status, "%s", got.body)
	require.Equal(t, "store_unavailable too_slow", got.said(t))
	idle()
	require.Equal(t, 503, w.add(id, items(1000, 1)...).status)
	idle()
	w.h.within = 0

	// A segment goes missing in the store.
	object := ""
	for _, name := range w.mem.under("/v/") {
		if len(w.mem.objects[name]) > 4096 {
			object = name
		}
	}
	w.mem.meets(func(op, key string) error {
		if op == "get" && key == object {
			return errAway
		}
		return nil
	})
	require.Equal(t, 503, w.post(path, query).status)
	idle()
	w.mem.meets(nil)
	require.Equal(t, 120, w.holds(id))
	require.Equal(t, []string{"0", "1", "2", "3", "4"}, names(w.nearest(id, query)))
}

// A collection that is deleted, or written to, while a query reads it: the answer is one state, or that it is gone.
func TestQuery_WhileTheCollectionChanges(t *testing.T) {
	w := newWorld(t)
	id := w.collection("moving", 1, "l2")
	w.added(id, items(0, 3)...)
	w.added(id, items(3, 3)...)
	path := collections + "/" + id
	var did atomic.Bool // the deletion opens segments too
	w.h.opened = func() {
		if did.CompareAndSwap(false, true) {
			if got := w.do(w.token, "DELETE", path+"/items", `{"ids":["0"]}`); got.status != 200 {
				t.Errorf("%s", got.body)
			}
		}
	}
	got := names(w.nearest(id, map[string]any{"vector": []float32{0}, "k": 9}))
	require.True(t, slices.Equal(got, []string{"0", "1", "2", "3", "4", "5"}) || slices.Equal(got, []string{"1", "2", "3", "4", "5"}), "%v", got)

	w.h.opened = nil
	var gone sync.Once
	w.mem.meets(func(op, key string) error {
		if op == "get" && strings.Contains(key, "/v/") {
			gone.Do(func() {
				w.mem.meets(nil)
				if got := w.do(w.token, "DELETE", path, ""); got.status != 200 {
					t.Errorf("%s", got.body)
				}
			})
		}
		return nil
	})
	require.Equal(t, "file_not_found", w.post(path+"/query", map[string]any{"vector": []float32{0}, "k": 9}).said(t))
}
