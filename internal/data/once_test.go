package data

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/testkit"
)

// lose empties the cache of the answers: what a repeat finds then is what a stop before the answer leaves, too.
func (w *world) lose() { w.kept.FakeCache = testkit.Cache(testkit.Clock(w.h.Gate.Clock.Now())) }

func (w *world) commits() int { return len(w.mem.under("/log/")) }

func TestOnce_ExecAfterALossOfTheCache(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	body := map[string]any{"file": id, "base": 1, "statements": list("INSERT INTO t VALUES (1)")}
	first := w.post("me/sql/exec", body, "Idempotency-Key", "k")
	require.Equal(t, 200, first.status, "%s", first.body)
	require.Equal(t, 200, w.exec(id, 2, "INSERT INTO t VALUES (2)").status)
	commits := w.commits()
	w.lose()
	again := w.post("me/sql/exec", body, "Idempotency-Key", "k")
	require.Equal(t, 200, again.status, "%s", again.body)
	require.JSONEq(t, fmt.Sprintf(`{"version":2,"commit":%v,"changed":null}`, first.json(t)["commit"]), string(again.body))
	require.Equal(t, commits, w.commits())
	require.Equal(t, "[[2]]", w.rows(id, "SELECT count(*) FROM t"))

	w.lose()
	body["statements"] = list("INSERT INTO t VALUES (3)")
	require.Equal(t, "idempotency_conflict", w.post("me/sql/exec", body, "Idempotency-Key", "k").said(t))
}

// What came after the first request and matches its filter stays.
func TestOnce_DeleteItemsAfterALossOfTheCache(t *testing.T) {
	w := newWorld(t)
	id := w.collection("c", 1, "l2")
	items := collections + "/" + id + "/items"
	put := func(name string) {
		got := w.do(w.token, "POST", items, `{"items":[{"id":"`+name+`","vector":[1],"tags":{"a":"b"}}]}`)
		require.Equal(t, 200, got.status, "%s", got.body)
	}
	del := func() answer { return w.do(w.token, "DELETE", items, `{"filter":{"a":"b"}}`, "Idempotency-Key", "k") }
	put("one")
	first := del()
	require.Equal(t, 200, first.status, "%s", first.body)
	require.EqualValues(t, 1, first.json(t)["deleted"])
	put("two")
	w.lose()
	again := del()
	require.Equal(t, 200, again.status, "%s", again.body)
	require.JSONEq(t, fmt.Sprintf(`{"commit":%v,"deleted":null}`, first.json(t)["commit"]), string(again.body))
	require.Equal(t, 1, w.holds(id))
}

// Also when the first request found nothing: what matches since is not its to delete.
func TestOnce_DeleteItemsThatMatchedNothing(t *testing.T) {
	w := newWorld(t)
	id := w.collection("c", 1, "l2")
	items := collections + "/" + id + "/items"
	before := w.commits()
	require.Equal(t, 200, w.do(w.token, "DELETE", items, `{"filter":{"a":"b"}}`).status)
	require.Equal(t, before, w.commits(), "without a key nothing is written")
	first := w.do(w.token, "DELETE", items, `{"filter":{"a":"b"}}`, "Idempotency-Key", "k")
	require.Equal(t, 200, first.status, "%s", first.body)
	require.EqualValues(t, 0, first.json(t)["deleted"])
	require.Equal(t, before+1, w.commits())
	got := w.do(w.token, "POST", items, `{"items":[{"id":"one","vector":[1],"tags":{"a":"b"}}]}`)
	require.Equal(t, 200, got.status, "%s", got.body)
	w.lose()
	again := w.do(w.token, "DELETE", items, `{"filter":{"a":"b"}}`, "Idempotency-Key", "k")
	require.Equal(t, 200, again.status, "%s", again.body)
	require.Equal(t, first.json(t)["commit"], again.json(t)["commit"])
	require.Equal(t, 1, w.holds(id))
}

// between runs other once, just before the next commit is written.
func (w *world) between(other func()) {
	var once atomic.Bool
	w.mem.meets(func(op, key string) error {
		if op == "put" && strings.Contains(key, "/log/") && once.CompareAndSwap(false, true) {
			other()
		}
		return nil
	})
}

// A deletion that matches nothing meets each other writer of the collection, and neither is refused.
func TestOnce_NothingMatchedMeetsOthers(t *testing.T) {
	w := newWorld(t)
	id := w.collection("c", 1, "l2")
	one := collections + "/" + id
	none := func(key string) answer {
		return w.do(w.token, "DELETE", one+"/items", `{"filter":{"a":"b"}}`, "Idempotency-Key", key)
	}
	put := func() answer { return w.do(w.token, "POST", one+"/items", `{"items":[{"id":"x","vector":[1]}]}`) }
	var inner answer
	w.between(func() { inner = none("k1") })
	outer := none("k2")
	require.Equal(t, []int{200, 200}, []int{inner.status, outer.status}, "%s %s", inner.body, outer.body)
	w.between(func() { inner = put() })
	outer = none("k3")
	require.Equal(t, []int{200, 200}, []int{inner.status, outer.status}, "%s %s", inner.body, outer.body)
	w.between(func() { inner = none("k4") })
	outer = put()
	require.Equal(t, []int{200, 200}, []int{inner.status, outer.status}, "%s %s", inner.body, outer.body)
	require.Equal(t, 1, w.holds(id))

	w.between(func() { inner = none("k5") })
	outer = w.do(w.token, "DELETE", one, "", "Idempotency-Key", "gone")
	require.Equal(t, []int{200, 200}, []int{inner.status, outer.status}, "%s %s", inner.body, outer.body)
	require.Equal(t, 404, w.do(w.token, "GET", one, "").status)

	one = collections + "/" + w.collection("d", 1, "l2")
	w.between(func() { inner = w.do(w.token, "DELETE", one, "", "Idempotency-Key", "gone2") })
	outer = none("k6")
	require.Equal(t, []int{200, 404}, []int{inner.status, outer.status}, "%s %s", inner.body, outer.body)
}

func TestOnce_ForgetAfterALossOfTheCache(t *testing.T) {
	w := newWorld(t)
	path := "me/memory/" + w.remember(map[string]any{"text": "a"})["id"].(string)
	other := "me/memory/" + w.remember(map[string]any{"text": "b"})["id"].(string)
	require.Equal(t, 204, w.do(w.token, "DELETE", path, "", "Idempotency-Key", "k").status)
	commits := w.commits()
	w.lose()
	require.Equal(t, 204, w.do(w.token, "DELETE", path, "", "Idempotency-Key", "k").status)
	require.Equal(t, commits, w.commits())
	w.lose()
	require.Equal(t, "idempotency_conflict", w.do(w.token, "DELETE", other, "", "Idempotency-Key", "k").said(t))
	require.Equal(t, 200, w.do(w.token, "GET", other, "").status)
	w.lose()
	require.Equal(t, 404, w.do(w.token, "DELETE", path, "", "Idempotency-Key", "another").status)
}

// A collection that was made at the same path since is another one.
func TestOnce_DeleteCollectionAfterALossOfTheCache(t *testing.T) {
	w := newWorld(t)
	id := w.collection("c", 1, "l2")
	for _, name := range []string{id, "path:c"} {
		del := func() answer { return w.do(w.token, "DELETE", collections+"/"+name, "", "Idempotency-Key", "k"+name) }
		first := del()
		require.Equal(t, 200, first.status, "%s", first.body)
		w.lose()
		again := del()
		require.Equal(t, 200, again.status, "%s", again.body)
		require.Equal(t, first.json(t), again.json(t))
		next := w.collection("c", 1, "l2")
		w.lose()
		again = del()
		require.Equal(t, 200, again.status, "%s", again.body)
		require.Equal(t, first.json(t), again.json(t))
		require.Equal(t, 200, w.do(w.token, "GET", collections+"/"+next, "").status, "the new one stays")
	}
}

// A removal in several commits that broke off after the first is finished by the repeat.
func TestOnce_DeleteCollectionFinishesWhatIsLeft(t *testing.T) {
	w := newWorld(t)
	id := w.collection("c", 1, "l2")
	for i := range 101 {
		got := w.do(w.token, "POST", collections+"/"+id+"/items", fmt.Sprintf(`{"items":[{"id":"i%d","vector":[1]}]}`, i))
		require.Equal(t, 200, got.status, "%s", got.body)
	}
	before := w.commits()
	w.mem.meets(func(_, key string) error {
		// Nothing answers any more once the first commit of the removal stands.
		if strings.Contains(key, "/log/") && w.commits() > before {
			return errors.New("the store is gone")
		}
		return nil
	})
	del := func() answer { return w.do(w.token, "DELETE", collections+"/"+id, "", "Idempotency-Key", "k") }
	require.GreaterOrEqual(t, del().status, 500)
	w.mem.meets(nil)
	require.Equal(t, before+1, w.commits())
	w.lose()
	got := del()
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, before+2, w.commits())
	require.Empty(t, w.do(w.token, "GET", "me/files", "").json(t)["files"])
	sid, err := space.NewID(w.issuer.Tenant, w.user)
	require.NoError(t, err)
	require.Empty(t, w.mem.under(sid.Key("v/")))
}
