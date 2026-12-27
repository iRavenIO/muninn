package data

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

const collections = "me/collections"

// collection makes one in the caller's own space and gives its id.
func (w *world) collection(path string, dimension int, distance string) string {
	w.t.Helper()
	got := w.post(collections, map[string]any{"path": path, "dimension": dimension, "distance": distance})
	require.Equal(w.t, 201, got.status, "%s", got.body)
	return got.json(w.t)["id"].(string)
}

// thing is an item as a caller sends it.
type thing struct {
	ID     string         `json:"id"`
	Vector []float32      `json:"vector"`
	Text   string         `json:"text,omitempty"`
	Tags   map[string]any `json:"tags,omitempty"`
}

func (w *world) add(id string, items ...thing) answer {
	w.t.Helper()
	return w.post(collections+"/"+id+"/items", map[string]any{"items": items})
}

func (w *world) added(id string, items ...thing) {
	w.t.Helper()
	got := w.add(id, items...)
	require.Equal(w.t, 200, got.status, "%s", got.body)
	require.EqualValues(w.t, len(items), got.json(w.t)["items"])
}

func (w *world) remove(id string, what map[string]any) answer {
	w.t.Helper()
	b, err := json.Marshal(what)
	require.NoError(w.t, err)
	return w.do(w.token, "DELETE", collections+"/"+id+"/items", string(b))
}

func (w *world) removed(id string, want int, what map[string]any) {
	w.t.Helper()
	got := w.remove(id, what)
	require.Equal(w.t, 200, got.status, "%s", got.body)
	require.EqualValues(w.t, want, got.json(w.t)["deleted"])
}

// found is an item of an answer.
type found struct {
	ID       string
	Distance float64
	Text     *string
	Tags     map[string]any
}

func (w *world) nearest(id string, query map[string]any) []found {
	w.t.Helper()
	got := w.post(collections+"/"+id+"/query", query)
	require.Equal(w.t, 200, got.status, "%s", got.body)
	var out struct {
		Items  []found
		Commit uint64
	}
	require.NoError(w.t, json.Unmarshal(got.body, &out))
	require.Positive(w.t, out.Commit)
	require.NotNil(w.t, out.Items)
	return out.Items
}

func names(items []found) []string {
	out := []string{}
	for _, i := range items {
		out = append(out, i.ID)
	}
	return out
}

// holds is how many items a collection says it has.
func (w *world) holds(id string) int {
	w.t.Helper()
	got := w.do(w.token, "GET", collections+"/"+id, "")
	require.Equal(w.t, 200, got.status, "%s", got.body)
	return int(got.json(w.t)["items"].(float64))
}

func TestItems_ReplaceAndDelete_NotReturned(t *testing.T) {
	w := newWorld(t)
	id := w.collection("things", 2, "l2")
	w.added(id, thing{ID: "a", Vector: []float32{1, 0}, Text: "old", Tags: map[string]any{"n": 1}}, thing{ID: "b", Vector: []float32{2, 0}},
		thing{ID: "c", Vector: []float32{3, 0}})
	w.added(id, thing{ID: "a", Vector: []float32{9, 0}, Text: "new"})
	all := map[string]any{"vector": []float32{0, 0}, "k": 10}
	got := w.nearest(id, all)
	require.Equal(t, []string{"b", "c", "a"}, names(got))
	require.Equal(t, "new", *got[2].Text)
	require.Empty(t, got[2].Tags, "nothing of the replaced one is left")
	require.Nil(t, got[0].Text)
	require.Equal(t, 9.0, got[2].Distance)
	require.Equal(t, 3, w.holds(id))
	// The old one is not found by what it was either.
	require.Empty(t, w.nearest(id, map[string]any{"vector": []float32{0, 0}, "k": 10, "filter": map[string]any{"n": 1}}))

	w.removed(id, 1, map[string]any{"ids": []string{"b", "b", "not there"}})
	require.Equal(t, []string{"c", "a"}, names(w.nearest(id, all)))
	require.Equal(t, 2, w.holds(id))
	// Once more is nothing, and writes nothing.
	before := len(w.mem.under("/log/"))
	w.removed(id, 0, map[string]any{"ids": []string{"b"}})
	require.Len(t, w.mem.under("/log/"), before)
	// Put in again, it is there again.
	w.added(id, thing{ID: "b", Vector: []float32{0, 1}})
	require.Equal(t, []string{"b", "c", "a"}, names(w.nearest(id, all)))
	require.Equal(t, 3, w.holds(id))
}

func seeded(t *testing.T) *rand.Rand {
	seed := rand.Uint64()
	if s, err := strconv.ParseUint(os.Getenv("MUNINN_SEED"), 10, 64); err == nil {
		seed = s
	}
	t.Logf("MUNINN_SEED=%d", seed)
	return rand.New(rand.NewPCG(seed, 1))
}

// plain is a search over all items that shares nothing with the one that is tested.
func plain(live map[string]thing, distance string, to []float32, k int, keep func(thing) bool) []found {
	out := []found{}
	for _, it := range live {
		if keep != nil && !keep(it) {
			continue
		}
		var product, a, b, apart float64
		for i := range to {
			x, y := float64(it.Vector[i]), float64(to[i])
			product, a, b, apart = product+x*y, a+x*x, b+y*y, apart+(x-y)*(x-y)
		}
		var d float64
		switch distance {
		case "l2":
			d = math.Sqrt(apart)
		case "dot":
			d = -product
		case "cosine":
			d = 1
			if a > 0 && b > 0 {
				d = 1 - product/(math.Sqrt(a)*math.Sqrt(b))
			}
		}
		out = append(out, found{ID: it.ID, Distance: d})
	}
	slices.SortFunc(out, func(a, b found) int {
		return cmp.Or(cmp.Compare(a.Distance, b.Distance), strings.Compare(a.ID, b.ID))
	})
	return out[:min(k, len(out))]
}

// The answer of a query is that of a plain search over the items that are there, whatever was replaced, deleted and
// put in again, with a filter and without, and when many are equally far.
func TestQuery_EqualsPlainSearch(t *testing.T) {
	for _, distance := range domain.Distances() {
		t.Run(distance, func(t *testing.T) {
			t.Parallel()
			w, r := newWorld(t), seeded(t)
			const dimension = 6
			id := w.collection("random", dimension, distance)
			live := map[string]thing{}
			vector := func() []float32 {
				v := make([]float32, dimension)
				for i := range v {
					// Small whole numbers: many are equally far, some are zeros throughout, and no sum is rounded.
					v[i] = float32(r.IntN(5) - 2)
				}
				if r.IntN(40) == 0 {
					clear(v)
				}
				return v
			}
			item := func(n int) thing {
				return thing{ID: fmt.Sprintf("item é %d", n), Vector: vector(), Text: fmt.Sprintf("text %d", r.IntN(1000)),
					Tags: map[string]any{"group": r.IntN(4), "odd": r.IntN(2) == 1}}
			}
			put := func(from, to int, pick func(int) int) {
				seen, list := map[int]bool{}, []thing{}
				for n := from; n < to; n++ {
					if m := pick(n); !seen[m] {
						seen[m] = true
						list = append(list, item(m))
					}
				}
				w.added(id, list...)
				for _, it := range list {
					live[it.ID] = it
				}
			}
			drop := func(count int) {
				var gone []string
				for name := range live {
					if len(gone) < count {
						gone = append(gone, name)
					}
				}
				w.removed(id, len(gone), map[string]any{"ids": gone})
				for _, name := range gone {
					delete(live, name)
				}
			}
			same := func(n int) int { return n }
			some := func(int) int { return r.IntN(2100) }
			for from := 0; from < 2000; from += 400 {
				put(from, from+400, same)
			}
			for round := range 4 {
				put(0, 300, some) // replaces, and puts back what was deleted
				drop(100)
				require.Equal(t, len(live), w.holds(id))
				for range 12 {
					to, k := vector(), 1+r.IntN(100)
					query := map[string]any{"vector": to, "k": k}
					var keep func(thing) bool
					if r.IntN(2) == 0 {
						group, odd := r.IntN(5), r.IntN(2) == 1
						query["filter"] = map[string]any{"group": group, "odd": odd}
						keep = func(i thing) bool { return i.Tags["group"] == group && i.Tags["odd"] == odd }
					}
					got, want := w.nearest(id, query), plain(live, distance, to, k, keep)
					require.Equal(t, names(want), names(got), "round %d, %v", round, query)
					for i := range want {
						require.InDelta(t, want[i].Distance, got[i].Distance, 1e-12)
						require.Equal(t, live[want[i].ID].Text, *got[i].Text)
						require.EqualValues(t, live[want[i].ID].Tags["group"], got[i].Tags["group"])
					}
				}
			}
			// By a filter, over all segments.
			many := 0
			for name, i := range live {
				if i.Tags["group"] == 1 {
					many++
					delete(live, name)
				}
			}
			w.removed(id, many, map[string]any{"filter": map[string]any{"group": 1}})
			to := vector()
			require.Equal(t, names(plain(live, distance, to, 100, nil)), names(w.nearest(id, map[string]any{"vector": to, "k": 100})))
			require.Equal(t, len(live), w.holds(id))
		})
	}
}

func TestFilter_Tags(t *testing.T) {
	w := newWorld(t)
	id := w.collection("tagged", 1, "l2")
	item := func(name string, tags string) string {
		return `{"id":"` + name + `","vector":[0],"tags":` + tags + `}`
	}
	list := []string{item("text", `{"t":"1"}`), item("whole", `{"t":1}`), item("fraction", `{"t":1.0}`), item("true", `{"t":true}`),
		item("false", `{"t":false}`), item("zero", `{"t":0}`), item("two", `{"t":1,"u":"x"}`), item("none", `{}`),
		item("deep key", `{"t.u":"dot","[0]":"place","$":"root","é":"ü"}`), item("large", `{"t":9007199254740993}`),
		item("larger", `{"t":123456789012345678901234567890}`), item("capitals", `{"T":"1"}`), item("control", `{"t":"a\nb"}`),
		item("like", `{"t":"%"}`), item("empty", `{"t":""}`), item("half", `{"t":0.5}`), item("quoted", `{"t":"say \"t\":1,"}`)}
	got := w.do(w.token, "POST", collections+"/"+id+"/items", `{"items":[`+strings.Join(list, ",")+`]}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	for filter, want := range map[string][]string{
		`{"t":"1"}`: {"text"}, `{"t":1}`: {"fraction", "two", "whole"}, `{"t":1.0}`: {"fraction", "two", "whole"},
		`{"t":true}`: {"true"}, `{"t":false}`: {"false"}, `{"t":0}`: {"zero"}, `{"t":1,"u":"x"}`: {"two"}, `{"t":1,"u":"y"}`: {},
		`{"t.u":"dot"}`: {"deep key"}, `{"[0]":"place"}`: {"deep key"}, `{"$":"root"}`: {"deep key"}, `{"é":"ü"}`: {"deep key"},
		`{"t":9007199254740993}`: {"large"}, `{"t":9007199254740992}`: {}, `{"t":123456789012345678901234567890}`: {"larger"},
		`{"T":"1"}`: {"capitals"}, `{"t":"a\nb"}`: {"control"}, `{"t":"%"}`: {"like"}, `{"t":""}`: {"empty"}, `{"t":0.5}`: {"half"},
		`{"t":"say \"t\":1,"}`: {"quoted"}, `{"absent":1}`: {}, `{"u":"X"}`: {},
	} {
		got := w.do(w.token, "POST", collections+"/"+id+"/query", `{"vector":[0],"k":100,"filter":`+filter+`}`)
		require.Equal(t, 200, got.status, "%s %s", filter, got.body)
		var out struct{ Items []found }
		require.NoError(t, json.Unmarshal(got.body, &out))
		require.Equal(t, want, names(out.Items), filter)
	}
	require.Len(t, w.nearest(id, map[string]any{"vector": []int{0}, "k": 100, "filter": map[string]any{}}), len(list), "no filter")
	// A number comes back as it was written.
	raw := w.do(w.token, "POST", collections+"/"+id+"/query", `{"vector":[0],"k":1,"filter":{"t":123456789012345678901234567890}}`)
	require.Contains(t, string(raw.body), `"tags":{"t":123456789012345678901234567890}`)
	// An empty filter would delete everything: that is said by deleting the collection.
	require.Equal(t, "invalid_request", w.remove(id, map[string]any{"filter": map[string]any{}}).said(t))
	w.removed(id, 3, map[string]any{"filter": map[string]any{"t": 1}})
	require.Equal(t, len(list)-3, w.holds(id))
}

func TestDimensionMismatch(t *testing.T) {
	w := newWorld(t)
	id := w.collection("three", 3, "")
	w.added(id, thing{ID: "a", Vector: []float32{1, 2, 3}})
	for _, v := range [][]float32{{1, 2}, {1, 2, 3, 4}, {}, make([]float32, 5000)} {
		got := w.add(id, thing{ID: "ok", Vector: []float32{1, 1, 1}}, thing{ID: "b", Vector: v})
		require.Equal(t, 400, got.status)
		require.Equal(t, "dimension_mismatch", got.said(t))
		require.JSONEq(t, `{"dimension":3,"item":1}`, details(t, got))
		got = w.post(collections+"/"+id+"/query", map[string]any{"vector": v, "k": 1})
		require.Equal(t, "dimension_mismatch", got.said(t))
	}
	// Nothing is read past one number too many.
	got := w.do(w.token, "POST", collections+"/"+id+"/items", `{"items":[{"id":"b","vector":[1,2,3,4,"no number"]}]}`)
	require.Equal(t, "dimension_mismatch", got.said(t))
	require.Equal(t, 1, w.holds(id), "a request that is refused leaves nothing")
}

func details(t *testing.T, a answer) string {
	t.Helper()
	b, err := json.Marshal(a.json(t)["error"].(map[string]any)["details"])
	require.NoError(t, err)
	return string(b)
}

func items(from, count int) []thing {
	out := []thing{}
	for n := from; n < from+count; n++ {
		out = append(out, thing{ID: strconv.Itoa(n), Vector: []float32{float32(n)}, Tags: map[string]any{"n": n}})
	}
	return out
}

func TestMaxItems(t *testing.T) {
	w := newWorld(t)
	most := int64(10)
	w.h.MaxItems = func() int64 { return most }
	id := w.collection("few", 1, "l2")
	w.added(id, items(0, 8)...)
	got := w.add(id, items(7, 4)...)
	require.Equal(t, 413, got.status)
	require.Equal(t, "space_full collection", got.said(t))
	require.Equal(t, 8, w.holds(id))
	w.added(id, items(6, 4)...) // two of them are known
	require.Equal(t, 10, w.holds(id))
	w.added(id, items(0, 10)...) // all of them
	w.removed(id, 1, map[string]any{"ids": []string{"3"}})
	require.Equal(t, "space_full collection", w.add(id, items(10, 2)...).said(t))
	w.added(id, items(10, 1)...)
	// A limit that is lowered below what is there keeps new ones out and lets the old ones be written.
	most = 5
	require.Equal(t, "space_full collection", w.add(id, items(11, 1)...).said(t))
	w.added(id, items(4, 2)...)

	// Writers that come at once do not pass it together.
	most = 50
	other := w.collection("race", 1, "l2")
	var all sync.WaitGroup
	statuses := make(chan int, 32)
	for n := range 16 {
		all.Go(func() {
			token := w.issuer.Token(t, map[string]any{"sub": w.user})
			b, err := json.Marshal(map[string]any{"items": items(100*n, 10)})
			if err != nil {
				t.Error(err)
				return
			}
			for {
				got := w.do(token, "POST", collections+"/"+other+"/items", string(b))
				if got.status != http.StatusTooManyRequests {
					statuses <- got.status
					return
				}
			}
		})
	}
	all.Wait()
	close(statuses)
	count := map[int]int{}
	for s := range statuses {
		count[s]++
	}
	require.Equal(t, map[int]int{200: 5, 413: 11}, count)
	require.Equal(t, 50, w.holds(other))
}

func TestCallerCannotWriteInsideCollection(t *testing.T) {
	w := newWorld(t)
	id := w.collection("mine", 1, "l2")
	w.added(id, thing{ID: "a", Vector: []float32{1}, Text: "kept"})
	listed := w.do(w.token, "GET", "me/files?prefix=mine.vec/", "").json(t)["files"].([]any)
	require.Len(t, listed, 2)
	for _, f := range listed {
		f := f.(map[string]any)
		require.Equal(t, "vectors", f["kind"])
		file, path := "me/files/"+f["id"].(string), "me/files/path:"+url.PathEscape(f["path"].(string))
		for _, a := range []answer{
			w.do(w.token, "PUT", path, "x", "odin-base", "1"),
			w.do(w.token, "DELETE", file, "", "odin-base", "1"), w.do(w.token, "DELETE", file+"?purge=true", "", "odin-base", "1"),
			w.do(w.token, "POST", file+"/move", `{"path":"out.db","base":1}`),
			w.do(w.token, "POST", file+"/restore", `{"base":1,"version":1}`),
		} {
			require.Equal(t, 400, a.status, "%s", a.body)
			require.Equal(t, "path_invalid inside_collection", a.said(t))
		}
	}
	for _, path := range []string{"mine.vec/collection.json", "mine.vec/seg-000000000002-1-0.db", "mine.VEC/x", "mine.vec/deep/x", "other.vec/x"} {
		got := w.do(w.token, "PUT", "me/files/path:"+url.PathEscape(path), "x", "odin-base", "0")
		require.Contains(t, []string{"path_invalid inside_collection", "version_conflict"}, got.said(t), path)
	}
	file := w.do(w.token, "PUT", "me/files/path:plain.txt", "x", "odin-base", "0").json(t)["file"].(map[string]any)["id"].(string)
	got := w.do(w.token, "POST", "me/files/"+file+"/move", `{"path":"mine.vec/seg-000000000009-1-0.db","base":1}`)
	require.Equal(t, "path_invalid inside_collection", got.said(t))
	// Statements reach no segment.
	for _, f := range listed {
		require.Equal(t, "sql_refused not_a_table", w.query(f.(map[string]any)["id"].(string), "SELECT 1").said(t))
	}
	require.Equal(t, "kept", *w.nearest(id, map[string]any{"vector": []float32{0}, "k": 1})[0].Text)
}

func TestCollections_MakeListAndDelete(t *testing.T) {
	w := newWorld(t)
	got := w.post(collections, map[string]any{"path": "folder/first", "dimension": 2})
	require.Equal(t, 201, got.status, "%s", got.body)
	first := got.json(t)
	id := first["id"].(string)
	require.True(t, ids.Valid(id, "col"))
	require.JSONEq(t, `{"id":"`+id+`","path":"folder/first","dimension":2,"distance":"cosine","embed":false,"items":0,"segments":0,"bytes":`+
		fmt.Sprint(first["bytes"])+`}`, string(got.body))
	require.Positive(t, first["bytes"])
	second := w.collection("a", 4096, "dot")
	w.added(id, thing{ID: "x", Vector: []float32{1, 1}})

	list := w.do(w.token, "GET", collections, "")
	require.Equal(t, 200, list.status)
	all := list.json(t)["collections"].([]any)
	require.Len(t, all, 2)
	require.Equal(t, second, all[0].(map[string]any)["id"], "by path")
	one := all[1].(map[string]any)
	require.EqualValues(t, 1, one["segments"])
	require.Greater(t, one["bytes"], first["bytes"])
	require.NotContains(t, one, "items", "to count them means to read them all")
	require.Equal(t, 1, w.holds(id))

	for body, want := range map[string]string{
		`{"path":"folder/first","dimension":2}`:                     "version_conflict",
		`{"path":"FOLDER/first","dimension":2}`:                     "path_invalid case_clash",
		`{"path":"x"}`:                                              "invalid_request",
		`{"path":"x","dimension":0}`:                                "invalid_request",
		`{"path":"x","dimension":-1}`:                               "invalid_request",
		`{"path":"x","dimension":4097}`:                             "invalid_request",
		`{"path":"x","dimension":"2"}`:                              "invalid_request",
		`{"path":"x","dimension":2,"distance":"l1"}`:                "invalid_request",
		`{"path":"x","dimension":2,"distance":"cosine\u0000"}`:      "invalid_request",
		`{"path":"x","dimension":2,"embed":true}`:                   "invalid_request",
		`{"path":"x","embed":true}`:                                 "embed_unavailable",
		`{"path":"x","embed":true,"distance":"l2"}`:                 "embed_unavailable",
		`{"path":"x","embed":"true"}`:                               "invalid_request",
		`{"path":"x","dimension":2,"id":"col_1"}`:                   "invalid_request",
		`{"dimension":2}`:                                           "invalid_request",
		`{"path":".muninn/x","dimension":2}`:                        "path_invalid reserved",
		`{"path":"folder/first.vec","dimension":2}`:                 "path_invalid inside_collection",
		`{"path":"folder/first.vec/deep","dimension":2}`:            "path_invalid inside_collection",
		`{"path":"../x","dimension":2}`:                             "path_invalid dot_part",
		`{"path":"x/","dimension":2}`:                               "path_invalid empty",
		`{"path":"` + strings.Repeat("a", 253) + `","dimension":2}`: "path_invalid part_too_long",
		`[]`: "invalid_request", ``: "invalid_request", `{"path":"x","dimension":2} {}`: "invalid_request",
	} {
		got := w.do(w.token, "POST", collections, body)
		require.Equal(t, want, got.said(t), body)
	}

	gone := w.do(w.token, "DELETE", collections+"/"+id, "")
	require.Equal(t, 200, gone.status, "%s", gone.body)
	require.Positive(t, gone.json(t)["commit"])
	for _, a := range []answer{w.do(w.token, "GET", collections+"/"+id, ""), w.do(w.token, "DELETE", collections+"/"+id, ""),
		w.add(id, thing{ID: "x", Vector: []float32{1, 1}}), w.remove(id, map[string]any{"ids": []string{"x"}}),
		w.post(collections+"/"+id+"/query", map[string]any{"vector": []float32{1, 1}, "k": 1})} {
		require.Equal(t, 404, a.status)
		require.Equal(t, "file_not_found", a.said(t))
	}
	// Nothing of it is left: neither in the space nor in the store.
	require.Len(t, w.mem.under("/v/"), 1)
	require.Empty(t, w.do(w.token, "GET", "me/files?prefix=folder/", "").json(t)["files"])
	require.Empty(t, w.do(w.token, "GET", "me/files?trash=1", "").json(t)["files"])
	w.collection("folder/first", 7, "l2")
}

func TestItems_Refused(t *testing.T) {
	w := newWorld(t)
	id := w.collection("strict", 1, "l2")
	item := func(rest string) string { return `{"items":[{"id":"ok","vector":[1]},` + rest + `]}` }
	many := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `%s{"id":"%d","vector":[1]}`, []string{"", ","}[min(i, 1)], i)
		}
		return `{"items":[` + b.String() + `]}`
	}
	tags := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `%s"k%d":1`, []string{"", ","}[min(i, 1)], i)
		}
		return `{"id":"x","vector":[1],"tags":{` + b.String() + `}}`
	}
	for name, body := range map[string]string{
		"no items": `{"items":[]}`, "no list": `{}`, "null": `{"items":null}`, "too many": many(501),
		"no id": item(`{"vector":[1]}`), "an empty id": item(`{"id":"","vector":[1]}`),
		"a long id": item(`{"id":"` + strings.Repeat("é", 129) + `","vector":[1]}`), "a number for an id": item(`{"id":1,"vector":[1]}`),
		"a zero byte in an id": item(`{"id":"a\u0000b","vector":[1]}`), "a line end in an id": item(`{"id":"a\nb","vector":[1]}`),
		"half a letter in an id": item(`{"id":"\ud800","vector":[1]}`), "an id twice": item(`{"id":"ok","vector":[2]}`),
		"no vector": item(`{"id":"x"}`), "null for a vector": item(`{"id":"x","vector":null}`), "text for a vector": item(`{"id":"x","vector":"AAAA"}`),
		"past a 32-bit float": item(`{"id":"x","vector":[1e39]}`), "past any float": item(`{"id":"x","vector":[-1e999]}`),
		"NaN": item(`{"id":"x","vector":[NaN]}`), "Infinity": item(`{"id":"x","vector":["Infinity"]}`), "null in a vector": item(`{"id":"x","vector":[null]}`),
		"a list in a vector": item(`{"id":"x","vector":[[1]]}`),
		"a long text":        item(`{"id":"x","vector":[1],"text":"` + strings.Repeat("a", 8193) + `"}`),
		"a list of texts":    item(`{"id":"x","vector":[1],"text":["a"]}`),
		"17 tags":            item(tags(17)), "deep tags": item(`{"id":"x","vector":[1],"tags":{"a":{"b":1}}}`), "a list in tags": item(`{"id":"x","vector":[1],"tags":{"a":[1]}}`),
		"null in tags": item(`{"id":"x","vector":[1],"tags":{"a":null}}`), "tags that are none": item(`{"id":"x","vector":[1],"tags":"a"}`),
		"an empty key": item(`{"id":"x","vector":[1],"tags":{"":1}}`), "a quote in a key": item(`{"id":"x","vector":[1],"tags":{"a\"b":1}}`),
		"a backslash in a key": item(`{"id":"x","vector":[1],"tags":{"a\\b":1}}`), "a control character in a key": item(`{"id":"x","vector":[1],"tags":{"a\nb":1}}`),
		"a key twice": item(`{"id":"x","vector":[1],"tags":{"a":1,"a":2}}`), "an endless tag": item(`{"id":"x","vector":[1],"tags":{"a":1e999}}`),
		"a zero byte in a tag": item(`{"id":"x","vector":[1],"tags":{"a":"b\u0000"}}`),
		"large tags":           item(`{"id":"x","vector":[1],"tags":{"a":"` + strings.Repeat("a", 4096) + `"}}`),
		"a long key":           item(`{"id":"x","vector":[1],"tags":{"` + strings.Repeat("k", 129) + `":1}}`),
		"an unknown field":     item(`{"id":"x","vector":[1],"metadata":{}}`), "a field twice": item(`{"id":"x","vector":[1],"vector":[1]}`),
		"no JSON": `{"items":[`, "two values": many(1) + many(1),
	} {
		got := w.do(w.token, "POST", collections+"/"+id+"/items", body)
		require.Equal(t, 400, got.status, "%s: %s", name, got.body)
		require.Contains(t, []string{"invalid_request", "invalid_request twice"}, got.said(t), name)
	}
	require.Zero(t, w.holds(id))
	require.Len(t, w.mem.under("/v/"), 1)
	// At their bounds they are taken.
	for name, body := range map[string]string{
		"500": many(500), "a long id": item(`{"id":"` + strings.Repeat("é", 128) + `","vector":[1]}`),
		"a long text": item(`{"id":"x","vector":[1],"text":"` + strings.Repeat("a", 8192) + `"}`), "16 tags": item(tags(16)),
		"a text with a zero byte": item(`{"id":"zero","vector":[1],"text":"a\u0000b"}`), "a small number": item(`{"id":"small","vector":[1e-45]}`),
		"a smaller number": item(`{"id":"smaller","vector":[1e-300]}`), "null for a text": item(`{"id":"x","vector":[1],"text":null,"tags":null}`),
	} {
		got := w.do(w.token, "POST", collections+"/"+id+"/items", body)
		require.Equal(t, 200, got.status, "%s: %s", name, got.body)
	}
	near := w.nearest(id, map[string]any{"vector": []float32{0}, "k": 3})
	require.Equal(t, []string{"smaller", "small"}, names(near)[:2])
	require.Equal(t, 0.0, near[0].Distance)
	require.InDelta(t, 1.4e-45, near[1].Distance, 1e-46)

	for name, body := range map[string]string{
		"no k": `{"vector":[1]}`, "k 0": `{"vector":[1],"k":0}`, "k 101": `{"vector":[1],"k":101}`, "k -1": `{"vector":[1],"k":-1}`,
		"half a k": `{"vector":[1],"k":1.5}`, "no vector": `{"k":1}`, "both": `{"vector":[1],"text":"a","k":1}`, "a text": `{"text":"a","k":1}`,
		"a deep filter": `{"vector":[1],"k":1,"filter":{"a":{"b":1}}}`, "a null filter value": `{"vector":[1],"k":1,"filter":{"a":null}}`,
		"an operator": `{"vector":[1],"k":1,"filter":{"$or":[{"a":1}]}}`, "a path in a key": `{"vector":[1],"k":1,"filter":{"a\".b":1}}`,
		"past a float": `{"vector":[1e40],"k":1}`, "an unknown field": `{"vector":[1],"k":1,"offset":1}`,
	} {
		got := w.do(w.token, "POST", collections+"/"+id+"/query", body)
		require.Equal(t, 400, got.status, "%s: %s", name, got.body)
		require.Equal(t, "invalid_request", got.said(t), name)
	}
	for name, body := range map[string]string{
		"nothing": `{}`, "both": `{"ids":["a"],"filter":{"a":1}}`, "no ids": `{"ids":[]}`, "a wrong id": `{"ids":[""]}`,
		"a number": `{"ids":[1]}`, "a deep filter": `{"filter":{"a":[1]}}`, "too many": `{"ids":["` + strings.Repeat(`a","`, 500) + `b"]}`,
	} {
		got := w.do(w.token, "DELETE", collections+"/"+id+"/items", body)
		require.Equal(t, 400, got.status, "%s: %s", name, got.body)
	}
}

// Cosine has no answer for a vector without a direction: it is 1 from every other, and never NaN.
func TestQuery_VectorsOfZeros(t *testing.T) {
	w := newWorld(t)
	id := w.collection("zeros", 2, "cosine")
	w.added(id, thing{ID: "zero", Vector: []float32{0, 0}}, thing{ID: "same", Vector: []float32{3, 0}}, thing{ID: "back", Vector: []float32{-1, 0}},
		thing{ID: "tiny", Vector: []float32{1e-45, 0}})
	require.Equal(t, []string{"same", "tiny", "zero", "back"}, names(w.nearest(id, map[string]any{"vector": []float32{1, 0}, "k": 9})))
	for _, i := range w.nearest(id, map[string]any{"vector": []float32{0, 0}, "k": 9}) {
		require.Equal(t, 1.0, i.Distance)
	}
}

func TestCollections_WhoMay(t *testing.T) {
	w := newWorld(t)
	id := w.collection("private", 1, "l2")
	w.added(id, thing{ID: "a", Vector: []float32{1}, Text: "mine"})
	group := ids.New("grp")
	reads, writes, none := ids.New("spc"), ids.New("spc"), ids.New("spc")
	for _, s := range []string{reads, writes, none} {
		w.shared[s] = domain.SharedSpace{ID: s, Name: s, Everyone: true}
		w.make(s)
	}
	set := func(id string, f func(*domain.SharedSpace)) { s := w.shared[id]; f(&s); w.shared[id] = s }
	set(writes, func(s *domain.SharedSpace) { s.Write = []string{group} })
	set(none, func(s *domain.SharedSpace) { s.Everyone, s.Read = false, []string{ids.New("grp")} })
	other := ids.New("usr")
	w.issuer.User(t, other, map[string]any{"groups": []string{group}})
	token := w.issuer.Token(t, map[string]any{"sub": other, "groups": []string{group}})

	body := `{"path":"c","dimension":1,"distance":"l2"}`
	item := `{"items":[{"id":"a","vector":[1]}]}`
	made := w.do(token, "POST", writes+"/collections", body)
	require.Equal(t, 201, made.status, "%s", made.body)
	there := writes + "/collections/" + made.json(t)["id"].(string)
	// All that a route could be asked, of a space that may be read and not written.
	require.Equal(t, 200, w.do(token, "POST", there+"/items", item).status)
	reader := w.token
	require.Equal(t, 200, w.do(reader, "GET", writes+"/collections", "").status)
	require.Equal(t, 200, w.do(reader, "GET", there, "").status)
	require.Equal(t, 200, w.do(reader, "POST", there+"/query", `{"vector":[1],"k":1}`).status)
	for _, a := range []answer{w.do(reader, "POST", writes+"/collections", body), w.do(reader, "POST", there+"/items", item),
		w.do(reader, "DELETE", there+"/items", `{"ids":["a"]}`), w.do(reader, "DELETE", there, "")} {
		require.Equal(t, 403, a.status, "%s", a.body)
		require.Equal(t, "forbidden", a.said(t))
	}
	require.Equal(t, 403, w.do(token, "POST", reads+"/collections", body).status)

	// Another user's space, a space that may not be read, and one that is not there are one thing.
	for _, space := range []string{w.user, none, ids.New("usr"), ids.New("spc")} {
		for _, c := range [][3]string{{"GET", "", ""}, {"POST", "", body}, {"GET", "/" + id, ""}, {"DELETE", "/" + id, ""}, {"POST", "/" + id + "/items", item},
			{"DELETE", "/" + id + "/items", `{"ids":["a"]}`}, {"POST", "/" + id + "/query", `{"vector":[1],"k":1}`}} {
			got := w.do(token, c[0], space+"/collections"+c[1], c[2])
			require.Equal(t, 404, got.status, "%v %s", c, got.body)
			require.Equal(t, "space_not_found", got.said(t))
		}
	}
	// A collection of another space is not told from none, in a space that is there.
	for _, name := range []string{id, ids.New("col"), "col_x", "..%2f..", "a"} {
		got := w.do(token, "POST", writes+"/collections/"+name+"/query", `{"vector":[1],"k":1}`)
		require.Equal(t, 404, got.status, "%s", got.body)
		require.Equal(t, "file_not_found", got.said(t))
		require.Empty(t, details2(t, got))
	}

	read, write := w.issuer.Key(t, "muninn.shared.read"), w.issuer.Key(t, "muninn.shared.read", "muninn.shared.write")
	require.Equal(t, 200, w.do(read, "GET", there, "").status)
	require.Equal(t, 403, w.do(read, "POST", there+"/items", item).status)
	require.Equal(t, 200, w.do(write, "POST", there+"/items", item).status)
	require.Equal(t, 404, w.do(write, "GET", w.user+"/collections", "").status)
	require.Equal(t, 401, w.do("nonsense", "GET", there, "").status)
}

func details2(t *testing.T, a answer) string {
	t.Helper()
	if d := details(t, a); d != "null" && d != "{}" {
		return d
	}
	return ""
}

// Two spaces that hold items of the same ids know nothing of each other, also in what a copy keeps of them.
func TestCollections_TwoSpacesWithTheSameIds(t *testing.T) {
	w := newWorld(t)
	other := *w
	other.user = ids.New("usr")
	w.issuer.User(t, other.user, nil)
	other.token = w.issuer.Token(t, map[string]any{"sub": other.user})
	mine, theirs := w.collection("c", 1, "l2"), other.collection("c", 1, "l2")
	w.added(mine, thing{ID: "a", Vector: []float32{1}, Text: "mine"}, thing{ID: "b", Vector: []float32{2}, Text: "mine"})
	other.added(theirs, thing{ID: "a", Vector: []float32{1}, Text: "theirs"})
	other.removed(theirs, 1, map[string]any{"ids": []string{"a", "b"}})
	for range 2 {
		got := w.nearest(mine, map[string]any{"vector": []float32{0}, "k": 9})
		require.Equal(t, []string{"a", "b"}, names(got))
		require.Equal(t, "mine", *got[0].Text)
		require.Empty(t, other.nearest(theirs, map[string]any{"vector": []float32{0}, "k": 9}))
	}
	require.Equal(t, 404, other.do(other.token, "GET", collections+"/"+mine, "").status)
	require.Equal(t, 2, w.holds(mine))
	require.Zero(t, other.holds(theirs))
}

func TestCollections_AMemberIsRecorded(t *testing.T) {
	w := newWorld(t)
	id := w.collection("seen", 1, "l2")
	w.added(id, thing{ID: "a", Vector: []float32{1}, Text: "words", Tags: map[string]any{"secretkey": "secretvalue"}})
	owner := w.member("owner")
	path := w.user + "/collections"
	got := w.do(owner, "POST", path+"/"+id+"/query", `{"vector":[1],"k":1,"filter":{"secretkey":"secretvalue"}}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Contains(t, string(got.body), "words")
	require.Equal(t, 200, w.do(owner, "GET", path, "").status)
	require.Equal(t, 200, w.do(owner, "GET", path+"/"+id, "").status)
	for _, a := range []answer{w.do(owner, "POST", path, `{"path":"x","dimension":1}`), w.do(owner, "POST", path+"/"+id+"/items", `{"items":[{"id":"b","vector":[1]}]}`),
		w.do(owner, "DELETE", path+"/"+id, "")} {
		require.Equal(t, 403, a.status, "%s", a.body)
	}
	require.Equal(t, 403, w.do(w.member("developer"), "GET", path, "").status)

	records := w.do(w.token, "GET", "me/access", "")
	require.Equal(t, 200, records.status)
	all := records.json(t)["records"].([]any)
	named := 0
	for _, r := range all {
		r := r.(map[string]any)
		require.Equal(t, "collection", r["query"])
		if r["file"] != nil {
			named++
		}
	}
	require.Equal(t, 2, named, "the query and the one that was looked at, by the file that says what it is")
	require.Len(t, all, 5)
	require.NotContains(t, string(records.body), "secret")
	require.NotContains(t, string(records.body), "seen")

	w.mode = "never"
	require.Equal(t, "content_closed", w.do(owner, "GET", path, "").said(t))
}

// A template's empty collection is one like any other.
func TestCollections_OfATemplate(t *testing.T) {
	w := newWorld(t)
	w.put("from/template.vec/collection.json", `{"v":1,"id":"col_01jgf4y8m1c5v7x9z2b4d6f8h0","dimension":1,"distance":"dot","embed":false,"embed_name":"","made_at":"2026-03-01T12:00:00.000Z"}`)
	w.added("col_01jgf4y8m1c5v7x9z2b4d6f8h0", items(0, 3)...)
	require.Equal(t, []string{"2", "1", "0"}, names(w.nearest("col_01jgf4y8m1c5v7x9z2b4d6f8h0", map[string]any{"vector": []float32{1}, "k": 9})))
}
