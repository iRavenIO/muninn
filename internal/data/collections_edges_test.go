package data

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// writers are a user in the own space, and a user who may write a shared one: the token and the name of the space.
func (w *world) writers() map[string][2]string {
	w.t.Helper()
	group, space, user := ids.New("grp"), ids.New("spc"), ids.New("usr")
	w.shared[space] = domain.SharedSpace{ID: space, Name: "s", Everyone: true, Write: []string{group}}
	w.make(space)
	w.issuer.User(w.t, user, map[string]any{"groups": []string{group}})
	return map[string][2]string{"owner": {w.token, "me"},
		"member": {w.issuer.Token(w.t, map[string]any{"sub": user, "groups": []string{group}}), space}}
}

// Who has no room left can make some: items can be deleted from a space that is full to its last byte.
func TestDeleteItems_FullSpace(t *testing.T) {
	w := newWorld(t)
	for name, who := range w.writers() {
		t.Run(name, func(t *testing.T) {
			w.bytes = 1 << 30
			token, base := who[0], who[1]+"/collections"
			got := w.do(token, "POST", base, `{"path":"full","dimension":1,"distance":"l2"}`)
			require.Equal(t, 201, got.status, "%s", got.body)
			path := base + "/" + got.json(t)["id"].(string)
			var all []string
			for n := range 20 {
				all = append(all, fmt.Sprintf(`{"id":"%d","vector":[1],"tags":{"n":%d}}`, n, n%2))
			}
			require.Equal(t, 200, w.do(token, "POST", path+"/items", `{"items":[`+strings.Join(all, ",")+`]}`).status)
			w.bytes = int64(w.do(token, "GET", who[1], "").json(t)["bytes"].(float64))

			one := `{"items":[{"id":"0","vector":[2]}]}`
			require.Equal(t, "space_full", w.do(token, "POST", path+"/items", one).said(t))
			got = w.do(token, "DELETE", path+"/items", `{"ids":["0"]}`)
			require.Equal(t, 200, got.status, "%s", got.body)
			// It is past the limit now, and the next one is taken all the same.
			got = w.do(token, "DELETE", path+"/items", `{"filter":{"n":1}}`)
			require.Equal(t, 200, got.status, "%s", got.body)
			require.EqualValues(t, 10, got.json(t)["deleted"])
			w.bytes = 1 // a limit that was lowered
			require.Equal(t, 200, w.do(token, "DELETE", path+"/items", `{"ids":["2"]}`).status)
			require.EqualValues(t, 8, w.do(token, "GET", path, "").json(t)["items"])
			require.Equal(t, "space_full", w.do(token, "POST", path+"/items", one).said(t), "nothing else goes past it")
			require.Equal(t, 200, w.do(token, "DELETE", path, "").status)
		})
	}
}

// A collection that can be made can be filled: its path leaves room for the longest name of a segment.
func TestCreateCollection_PathLeavesRoomForSegments(t *testing.T) {
	w := newWorld(t)
	long := func(n int) string { return strings.Repeat(strings.Repeat("a", 99)+"/", 10)[:n-1] + "b" }
	// 1,024 bytes less .vec/ and seg-<12 digits>-<9 digits>-<9 digits>.db.
	const most = 1024 - 5 - 39
	id := w.collection(long(most), 1, "l2")
	w.added(id, items(0, 1)...)
	w.removed(id, 1, map[string]any{"ids": []string{"0"}})
	for _, n := range []int{most + 1, 996, 1003, 1024} {
		got := w.post(collections, map[string]any{"path": long(1000) + strings.Repeat("c", max(0, n-1000)), "dimension": 1})
		if n <= 1000 {
			got = w.post(collections, map[string]any{"path": long(n), "dimension": 1})
		}
		require.Equal(t, 400, got.status, "%d %s", n, got.body)
		require.Equal(t, "path_invalid too_long", got.said(t))
	}
}

// quoted is all that v holds as text, also what stands in it as base64.
func quoted(v any) string {
	all := fmt.Sprintf("%q", v)
	return all + regexp.MustCompile(`[A-Za-z0-9+/]{40,}={0,2}`).ReplaceAllStringFunc(all, func(s string) string {
		b, _ := base64.StdEncoding.DecodeString(s)
		return string(b)
	})
}

// A repeat of sql/create is answered by the space, as it is now, to who may write it now. The cache knows no path.
func TestCreate_IdempotencyKey(t *testing.T) {
	w := newWorld(t)
	body := `{"path":"private/secretpath.db","statements":[{"sql":"CREATE TABLE t(a)"}]}`
	send := func(token, space, key, body string) answer {
		return w.do(token, "POST", space+"/sql/create", body, "Idempotency-Key", key)
	}
	first := send(w.token, "me", "k", body)
	require.Equal(t, 201, first.status, "%s", first.body)
	again := send(w.token, "me", "k", body)
	require.Equal(t, 201, again.status, "%s", again.body)
	require.JSONEq(t, string(first.body), string(again.body))
	t.Run("nothing of it in the cache", func(t *testing.T) { require.NotContains(t, quoted(w.cache), "secretpath") })
	require.Equal(t, "idempotency_conflict", send(w.token, "me", "k", `{"path":"other.db"}`).said(t))
	require.Equal(t, "version_conflict", send(w.token, "me", "l", body).said(t))
	require.Equal(t, "invalid_request", send(w.token, "me", "a b", body).said(t))

	t.Run("at once, one of them makes it", func(t *testing.T) {
		var all sync.WaitGroup
		got := make([]answer, 4)
		for i := range got {
			all.Go(func() { got[i] = send(w.token, "me", "together", `{"path":"together.db"}`) })
		}
		all.Wait()
		for _, a := range got {
			require.Equal(t, 201, a.status, "%s", a.body)
			require.JSONEq(t, string(got[0].body), string(a.body))
		}
	})
	t.Run("a file in the trash is not told", func(t *testing.T) {
		made := send(w.token, "me", "trash", `{"path":"secretpath-2.db"}`)
		require.Equal(t, 201, made.status, "%s", made.body)
		file := made.json(t)["file"].(map[string]any)["id"].(string)
		require.Equal(t, 200, w.do(w.token, "DELETE", "me/files/"+file, "", "odin-base", "1").status)
		again := send(w.token, "me", "trash", `{"path":"secretpath-2.db"}`)
		require.Equal(t, 404, again.status, "%s", again.body)
		require.Equal(t, "file_not_found", again.said(t))
	})
	t.Run("a file that is purged is not told", func(t *testing.T) {
		file := first.json(t)["file"].(map[string]any)["id"].(string)
		require.Equal(t, 200, w.do(w.token, "DELETE", "me/files/"+file+"?purge=true", "", "odin-base", "1").status)
		again := send(w.token, "me", "k", body)
		require.Equal(t, 404, again.status, "%s", again.body)
		require.Equal(t, "file_not_found", again.said(t))
		require.NotContains(t, string(again.body), "secretpath")
	})
	t.Run("nor to who has lost the space", func(t *testing.T) {
		who := w.writers()["member"]
		require.Equal(t, 201, send(who[0], who[1], "k", body).status)
		s := w.shared[who[1]]
		s.Write = nil
		w.shared[who[1]] = s
		require.Equal(t, 403, send(who[0], who[1], "k", body).status)
		s.Everyone = false
		w.shared[who[1]] = s
		again := send(who[0], who[1], "k", body)
		require.Equal(t, 404, again.status)
		require.Equal(t, "space_not_found", again.said(t))
	})
}

// A collection whose description cannot be read is shown as damaged, and can be removed by its path.
func TestCollection_Damaged(t *testing.T) {
	for name, damage := range map[string]func(w *world) string{
		"no description": func(w *world) string { w.put("a/b c.vec/collection.json", "secretwords"); return "" },
		"a later form": func(w *world) string {
			w.put("a/b c.vec/collection.json", `{"v":2,"id":"`+ids.New("col")+`","dimension":1,"distance":"l2","embed":false,"embed_name":"","made_at":""}`)
			return ""
		},
		"a lost object": func(w *world) string {
			id := w.collection("a/b c", 1, "l2")
			w.added(id, items(0, 2)...)
			file := w.do(w.token, "GET", "me/files?prefix="+url.QueryEscape("a/b c.vec/collection"), "").json(w.t)["files"].([]any)[0].(map[string]any)["id"].(string)
			w.mem.mu.Lock()
			defer w.mem.mu.Unlock()
			for name := range w.mem.objects {
				if strings.Contains(name, "/v/"+file+"/") {
					delete(w.mem.objects, name)
				}
			}
			w.h.known.Forget()
			return id
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			good := w.collection("good", 1, "l2")
			id := damage(w)
			got := w.do(w.token, "GET", collections, "")
			require.Equal(t, 200, got.status, "%s", got.body)
			list := got.json(t)["collections"].([]any)
			require.Len(t, list, 2, "%s", got.body)
			shown := list[0].(map[string]any)
			require.Equal(t, "a/b c", shown["path"])
			require.Equal(t, true, shown["damaged"])
			require.Len(t, shown, 4, "the path, the mark, the segments and the bytes")
			require.NotContains(t, string(got.body), "secretwords")
			require.NotContains(t, list[1], "damaged")
			if id != "" {
				require.Equal(t, 404, w.do(w.token, "DELETE", collections+"/"+id, "").status)
			}

			path := collections + "/" + url.PathEscape("path:a/b c")
			for _, other := range []string{"path:", "path:nothing", "path:a", "path:.muninn/search", "path:a/b c.vec", "path:../x"} {
				got := w.do(w.token, "DELETE", collections+"/"+url.PathEscape(other), "")
				require.Equal(t, 404, got.status, "%s %s", other, got.body)
				require.Equal(t, "file_not_found", got.said(t))
			}
			require.Equal(t, 404, w.do(w.token, "POST", path+"/items", `{"items":[{"id":"a","vector":[1]}]}`).status, "only to remove it")
			got = w.do(w.token, "DELETE", path, "")
			require.Equal(t, 200, got.status, "%s", got.body)
			require.Equal(t, 404, w.do(w.token, "DELETE", path, "").status)
			require.Len(t, w.do(w.token, "GET", collections, "").json(t)["collections"], 1)
			w.collection("a/b c", 1, "l2")
			require.Equal(t, 0, w.holds(good))
			w.whole()
		})
	}
}

// Muninn's own collections are not a caller's to remove, by their path either.
func TestCollection_RemoveByPath_NotMuninnsOwn(t *testing.T) {
	w := newWorld(t)
	w.collection("mine", 1, "l2")
	id, err := spaceID(w.issuer.Tenant, w.user)
	require.NoError(t, err)
	header, err := space.ReadHeader(t.Context(), w.mem, id)
	require.NoError(t, err)
	n, _, err := w.h.Gate.Spaces.Space(id, header).Commit(t.Context(), "muninn", []space.Change{{Op: domain.OpPut,
		Path: ".muninn/search.vec/collection.json", Kind: domain.KindVectors, Body: strings.NewReader("own"), Size: 3}})
	require.NoError(t, err)
	got := w.do(w.token, "DELETE", collections+"/"+url.PathEscape("path:.muninn/search"), "")
	require.Equal(t, 404, got.status, "%s", got.body)
	require.Equal(t, "file_not_found", got.said(t))
	again, err := space.ReadHeader(t.Context(), w.mem, id)
	require.NoError(t, err)
	st, err := w.h.Gate.Spaces.Space(id, again).State(t.Context())
	require.NoError(t, err)
	require.Equal(t, n, st.Head)
	require.NotNil(t, st.At(".muninn/search.vec/collection.json"))
}

func TestCollection_RemoveByPath_WhoMay(t *testing.T) {
	w := newWorld(t)
	who := w.writers()["member"]
	got := w.do(who[0], "POST", who[1]+"/collections", `{"path":"c","dimension":1}`)
	require.Equal(t, 201, got.status, "%s", got.body)
	require.Equal(t, 403, w.do(w.token, "DELETE", who[1]+"/collections/path:c", "").status)
	stranger := w.issuer.Token(t, nil)
	require.Equal(t, 404, w.do(stranger, "DELETE", w.user+"/collections/path:c", "").status)
	require.Equal(t, 200, w.do(who[0], "DELETE", who[1]+"/collections/path:c", "").status)
}

// To find a collection may mean to read what every one is: several at once, and within the time of the request.
func TestCollections_FindingIsBounded(t *testing.T) {
	w := newWorld(t)
	var id string
	for n := range 40 {
		id = w.collection(fmt.Sprintf("c%02d", n), 1, "l2")
	}
	var now, most, all atomic.Int64
	two := make(chan struct{})
	var once sync.Once
	w.mem.meets(func(op, key string) error {
		if op != "get" || !strings.Contains(key, "/v/") {
			return nil
		}
		all.Add(1)
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		if n >= 2 {
			once.Do(func() { close(two) })
		}
		select { // the first waits for a second one
		case <-two:
		case <-time.After(5 * time.Second):
			once.Do(func() { close(two) })
		}
		return nil
	})
	w.h.known.Forget()
	w.added(id, items(0, 1)...)
	require.GreaterOrEqual(t, most.Load(), int64(2), "one after the other")
	require.LessOrEqual(t, most.Load(), int64(16))
	require.LessOrEqual(t, all.Load(), int64(40+1))

	// The time of a request that is over ends that search too, before the body of a write is read.
	w.h.known.Forget()
	all.Store(0)
	w.h.within = time.Nanosecond
	for _, c := range [][3]string{{"POST", "/" + id + "/items", "no JSON"}, {"DELETE", "/" + id + "/items", "no JSON"}, {"DELETE", "/" + id, ""}, {"GET", "", ""}} {
		got := w.do(w.token, c[0], collections+c[1], c[2])
		require.Equal(t, 503, got.status, "%v %s", c, got.body)
		require.Equal(t, "store_unavailable too_slow", got.said(t))
	}
	require.Zero(t, all.Load())

	// What finding took is not there for the rest: each half alone would be in time.
	w.h.within = time.Second
	w.mem.meets(func(op, key string) error {
		if op == "get" && strings.Contains(key, "/v/") {
			// One of the 40 descriptions, and after them the segment.
			if n := all.Add(1); n == 1 || n == 41 {
				<-time.After(w.h.within * 7 / 10)
			}
		}
		return nil
	})
	got := w.add(id, items(1, 1)...)
	require.Equal(t, 503, got.status, "%s", got.body)
	require.Equal(t, "store_unavailable too_slow", got.said(t))
}

// A collection that goes away while the list is made is not a damaged one.
func TestCollections_ListWhileOneGoes(t *testing.T) {
	w := newWorld(t)
	w.collection("stays", 1, "l2")
	id := w.collection("goes", 1, "l2")
	w.h.known.Forget()
	var once sync.Once
	w.mem.meets(func(op, key string) error {
		if op == "get" && strings.Contains(key, "/v/") {
			once.Do(func() {
				w.mem.meets(nil)
				if got := w.do(w.token, "DELETE", collections+"/"+id, ""); got.status != 200 {
					t.Errorf("%s", got.body)
				}
				w.h.known.Forget()
			})
		}
		return nil
	})
	got := w.do(w.token, "GET", collections, "")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.NotContains(t, string(got.body), "damaged")
	require.Contains(t, string(got.body), "stays")
}

// longID is an id of 128 characters and 500 bytes.
func longID(n int) string { return fmt.Sprintf("%04d", n) + strings.Repeat("\U0001F600", 124) }

// What a filter finds can be more than one file may hold: then it is said in several, in one commit.
func TestDeleteItems_MoreThanOneFileHolds(t *testing.T) {
	w := newWorld(t)
	id := w.collection("many", 1, "l2")
	const count = 2000
	for from := 0; from < count; from += 500 {
		list := items(from, 500)
		for i := range list {
			list[i].ID, list[i].Tags = longID(from+i), map[string]any{"all": true, "first": from+i == 0}
		}
		w.added(id, list...)
	}
	head := w.do(w.token, "GET", "me", "").json(t)["head"].(float64)
	w.fileBytes = 1 << 20
	filter := map[string]any{"filter": map[string]any{"all": true}}

	// More than one commit takes: said, with nothing deleted, and a narrower filter goes on.
	w.fileBytes = 100 << 10
	got := w.remove(id, filter)
	require.Equal(t, 400, got.status, "%s", got.body)
	require.Equal(t, "invalid_request too_many", got.said(t))
	require.Equal(t, count, w.holds(id))
	w.removed(id, 1, map[string]any{"filter": map[string]any{"first": true}})

	w.fileBytes = 1 << 20
	w.removed(id, count-1, filter)
	require.Equal(t, 0, w.holds(id))
	now := w.do(w.token, "GET", collections+"/"+id, "").json(t)
	require.Greater(t, now["segments"], 6.0)
	require.Equal(t, head+2, w.do(w.token, "GET", "me", "").json(t)["head"], "one commit each")
	for _, f := range w.do(w.token, "GET", "me/files?limit=200", "").json(t)["files"].([]any) {
		if path := f.(map[string]any)["path"].(string); strings.Contains(path, "/seg-") && !strings.HasSuffix(path, "-0.db") {
			require.LessOrEqual(t, f.(map[string]any)["size"], float64(w.fileBytes), path)
		}
	}

	// So it is when the memory of a copy is too small for what was found.
	other := w.collection("other", 1, "l2")
	list := items(0, 500)
	for i := range list {
		list[i].ID, list[i].Tags = longID(i), map[string]any{"all": true}
	}
	w.added(other, list...)
	w.h.MemoryBytes = func() int64 { return 10 << 20 }
	require.Equal(t, "invalid_request too_many", w.remove(other, filter).said(t))
	w.h.MemoryBytes = func() int64 { return 1 << 30 }
	w.removed(other, 500, filter)
}

// Until segments are merged a collection takes only so many writes, and says so in words of its own.
func TestCollections_SegmentsFull(t *testing.T) {
	require.Equal(t, 999, maxSegments, "the write that would make the 1,000th is refused")
	w := newWorld(t)
	w.h.maxSegments = 3
	id := w.collection("a", 1, "l2")
	for n := range 3 {
		w.added(id, items(n, 1)...)
	}
	got := w.add(id, items(9, 1)...)
	require.Equal(t, 413, got.status)
	require.Equal(t, "segments_full", got.said(t))
	require.JSONEq(t, `{"max":3}`, details(t, got))
	w.removed(id, 1, map[string]any{"ids": []string{"0"}})
}

// A query of many small segments holds no more than was counted for it, and ends with its time.
func TestQuery_ManySegments_IsBounded(t *testing.T) {
	w := newWorld(t)
	id := w.collection("a", 1, "l2")
	for n := range 60 {
		w.added(id, items(n, 1)...)
	}
	w.h.MemoryBytes = func() int64 { return 64 << 20 }
	query := map[string]any{"vector": []float32{0}, "k": 5}
	var opened, least atomic.Int64
	least.Store(1 << 40)
	w.h.opened = func() {
		opened.Add(1)
		least.Store(min(least.Load(), w.h.room.used()))
		if w.h.room.used() > w.h.statementMemory() {
			t.Error("more than there is")
		}
	}
	w.h.known.Forget()
	require.Len(t, w.nearest(id, query), 5)
	require.EqualValues(t, 120, opened.Load(), "once for the ids and once for the vectors")
	require.Greater(t, least.Load(), int64(8<<20), "every fetch is counted")

	w.h.known.Forget()
	w.h.within = 300 * time.Millisecond
	var gets atomic.Int64
	w.mem.meets(func(op, key string) error {
		if op == "get" && strings.Contains(key, "/v/") && gets.Add(1) == 5 {
			<-time.After(w.h.within) // the store takes as long as the request may
		}
		return nil
	})
	got := w.do(w.token, "POST", collections+"/"+id+"/query", `{"vector":[0],"k":5}`)
	require.Equal(t, 503, got.status, "%s", got.body)
	require.Equal(t, "store_unavailable too_slow", got.said(t))
	require.Less(t, gets.Load(), int64(60))
	require.Zero(t, w.h.room.used())
}
