//go:build integration

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/index"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// The three services as processes against the real stores. The index service is told to stop while a new segment is
// stored and its commit is not written; the next one ends the merge. Then the user is deleted, and the store has no
// object of the user's space any more, while everything of the neighbour is there.
func TestDeletedUser_PrefixEmpty(t *testing.T) {
	s, ask, _ := dataSetup(t)
	stack := testkit.Stack(t)
	stack.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	store, objects, messages := stack.Cache(), stack.Blob(product), stack.Queue()
	require.NoError(t, messages.EnsureStreams(t.Context(), product))
	forget := func() {
		for _, k := range []string{"waiting", "deleted", "walk", "damaged"} {
			require.NoError(t, store.Del(context.Background(), cache.Key(product, "index", k)))
		}
	}
	forget()
	t.Cleanup(forget)

	// The way to the object store goes through a stand-in that can hold back the answer to a stored segment.
	real, err := url.Parse(stack.Var("DEV_OBJECT_STORE_ENDPOINT"))
	require.NoError(t, err)
	var hold atomic.Bool
	held := make(chan struct{})
	forward := httputil.NewSingleHostReverseProxy(real)
	standIn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/v/") || !hold.CompareAndSwap(true, false) {
			forward.ServeHTTP(w, r)
			return
		}
		kept := httptest.NewRecorder()
		forward.ServeHTTP(kept, r)
		if kept.Code/100 != 2 {
			t.Errorf("the segment was not stored: %d", kept.Code)
		}
		close(held)
		<-r.Context().Done()
	}))
	t.Cleanup(standIn.Close)
	settings := cache.Key("odin", "settings", product)
	b, found, err := store.Get(t.Context(), settings)
	require.NoError(t, err)
	require.True(t, found)
	var published struct {
		V      int                       `json:"v"`
		Values map[string]map[string]any `json:"values"`
	}
	require.NoError(t, json.Unmarshal([]byte(b), &published))
	published.Values["odin.resource.object_store.endpoint"]["value"] = standIn.URL
	setEntry(t, store, settings, published)

	another := func() { // a process has a folder and ports of its own
		s.env = append(s.env, "MUNINN_WORK_DIR="+t.TempDir(), "ODIN_HTTP_ADDR="+freeAddress(t), "ODIN_INTERNAL_ADDR="+freeAddress(t))
	}
	data := start(t, s, "data")
	send := func(want int, method, path, body string) map[string]any {
		t.Helper()
		status, answer, err := ask(method, path, body, nil)
		require.NoError(t, err)
		require.Equal(t, want, status, "%s\n%s", answer, data.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(answer), &out))
		return out
	}
	path := "collections/" + send(201, "POST", "collections", `{"path":"a","dimension":2,"distance":"l2"}`)["id"].(string)
	for n := range 12 {
		send(200, "POST", path+"/items", fmt.Sprintf(`{"items":[{"id":"secret%d","vector":[%d,0],"text":"secrettext"}]}`, n, n))
	}
	send(200, "DELETE", path+"/items", `{"ids":["secret3"]}`)
	list := func(prefix string) []string {
		all, err := objects.List(context.Background(), prefix, "")
		require.NoError(t, err)
		var names []string
		for _, o := range all {
			names = append(names, o.Key)
		}
		return names
	}
	user, _, _ := strings.Cut(strings.TrimPrefix(list("u/")[0], "u/"), "/")
	require.True(t, strings.HasPrefix(user, "usr_"), user)
	neighbour := "u/" + user + "0/v/kept"
	require.NoError(t, objects.Put(t.Context(), neighbour, strings.NewReader("x"), 1))

	holds := func() string {
		t.Helper()
		got := send(200, "POST", path+"/query", `{"vector":[0,0],"k":50}`)
		var ids []string
		for _, i := range got["items"].([]any) {
			ids = append(ids, i.(map[string]any)["id"].(string))
		}
		return strings.Join(ids, " ")
	}
	want := "secret0 secret1 secret2 secret4 secret5 secret6 secret7 secret8 secret9 secret10 secret11"
	require.Equal(t, want, holds())
	segments := func() float64 { return send(200, "GET", path, "")["segments"].(float64) }
	require.EqualValues(t, 13, segments())

	hold.Store(true)
	stopped := false
	another()
	var first *syncBuffer
	t.Run("told to stop in the middle of a merge", func(t *testing.T) {
		first = start(t, s, "index")
		select {
		case <-held:
			stopped = true
		case <-time.After(time.Minute):
			t.Error("no merge began", first.String())
		}
		require.NoError(t, first.cmd.Process.Signal(syscall.SIGTERM))
	})
	require.True(t, stopped)
	// It ended by itself, with exit code 0, and its log says neither that the merge was made nor that it failed.
	t.Logf("the log of the one that was stopped:\n%s", first.String())
	require.Contains(t, first.String(), `"service.ready"`)
	for _, never := range []string{"muninn.index.merged", "_failed", "muninn.index.fault", `"level":"ERROR"`, "secret"} {
		require.NotContains(t, first.String(), never)
	}
	require.EqualValues(t, 13, segments(), "nothing of the merge is in the space")
	require.Equal(t, want, holds())

	// The lease of the one that was stopped is gone, so the next does not wait for its end.
	another()
	next := start(t, s, "index")
	require.Eventually(t, func() bool { return segments() == 1 }, time.Minute, 100*time.Millisecond, next.String())
	require.Equal(t, want, holds())

	// The other clocks are asked before anything is removed by its age.
	for _, clock := range []func(context.Context) (time.Time, error){index.CacheTime(store), index.StoreTime(objects)} {
		now, err := clock(t.Context())
		require.NoError(t, err)
		require.WithinDuration(t, time.Now(), now, time.Minute)
	}

	another()
	accounts := start(t, s, "store")
	stored, err := objects.Get(t.Context(), "u/"+user+"/"+space.HeaderName)
	require.NoError(t, err)
	header, err := io.ReadAll(stored)
	require.NoError(t, errors.Join(err, stored.Close()))
	require.NoError(t, store.Del(t.Context(), testkit.UserEntry(user)))
	require.NoError(t, messages.Publish(t.Context(), "odin.heimdall.user.deleted", queue.Actor{Kind: "system", ID: "heimdall"},
		map[string]any{"user": user}))
	require.Eventually(t, func() bool { return len(list("u/"+user+"/")) == 0 }, time.Minute, 100*time.Millisecond,
		"%s\n%s", accounts.String(), next.String())
	// The last object goes before the worker has looked once more, tidied up and logged the end.
	require.Eventually(t, func() bool { return strings.Contains(next.String(), "muninn.index.space_removed") }, time.Minute,
		50*time.Millisecond, next.String())
	require.Equal(t, []string{index.ClockObject, neighbour}, list(""))
	require.NotEqual(t, 200, mustStatus(t, ask, "GET", path, ""))

	// The header is there again, as a copy that died leaves it or a backup brings it, and with it the user's record. The
	// token is good and gets nothing, nothing is written, and the walk and the sweep remove it.
	require.NoError(t, objects.Put(t.Context(), "u/"+user+"/"+space.HeaderName, bytes.NewReader(header), int64(len(header))))
	t.Cleanup(func() { require.NoError(t, store.Del(context.Background(), testkit.UserEntry(user))) })
	setEntry(t, store, testkit.UserEntry(user), map[string]any{"v": 1})
	for range 3 {
		require.Equal(t, 404, mustStatus(t, ask, "GET", "collections", ""))
		require.Equal(t, 404, mustStatus(t, ask, "POST", "collections", `{"path":"b","dimension":2,"distance":"l2"}`))
	}
	require.Equal(t, []string{"u/" + user + "/" + space.HeaderName}, list("u/"+user+"/"))
	require.NoError(t, store.Del(t.Context(), testkit.UserEntry(user)))
	require.NoError(t, store.Del(t.Context(), cache.Key(product, "index", "walk")))
	require.Eventually(t, func() bool { return len(list("u/"+user+"/")) == 0 }, 3*time.Minute, 100*time.Millisecond,
		"%s\n%s", accounts.String(), next.String())
	require.Contains(t, next.String(), "muninn.index.deleted_is_there")
	require.Equal(t, []string{index.ClockObject, neighbour}, list(""))
	for _, log := range []string{next.String(), accounts.String()} {
		require.NotContains(t, log, "secret")
	}
}

// The services against the real stores: the object with the key of a space is lost. The user's next request is refused
// by name, and nothing is written over what is there. With the object given back the space is as it was.
func TestSpace_TheKeyIsLost(t *testing.T) {
	s, ask, _ := dataSetup(t)
	stack := testkit.Stack(t)
	stack.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	objects := stack.Blob(product)
	all := func() []blob.Object {
		page, err := objects.List(t.Context(), "", "")
		require.NoError(t, err)
		return page
	}
	expect := func(t *testing.T, want int, holds, method, body string) {
		t.Helper()
		status, answer, err := ask(method, "collections", body, nil)
		require.NoError(t, err)
		require.Equal(t, want, status, answer)
		require.Contains(t, answer, holds)
	}
	s.env = append(s.env, "MUNINN_WORK_DIR="+t.TempDir())
	t.Run("a copy makes the space", func(t *testing.T) {
		start(t, s, "data")
		expect(t, 201, `"id"`, "POST", `{"path":"a","dimension":2,"distance":"l2"}`)
	})

	at := slices.IndexFunc(all(), func(o blob.Object) bool { return strings.HasSuffix(o.Key, "/"+space.HeaderName) })
	require.GreaterOrEqual(t, at, 0)
	header := all()[at].Key
	body, err := objects.Get(t.Context(), header)
	require.NoError(t, err)
	kept, err := io.ReadAll(body)
	require.NoError(t, errors.Join(err, body.Close()))
	require.NoError(t, objects.Delete(t.Context(), header))
	before := all()
	require.NotEmpty(t, before)

	s.env = append(s.env, "MUNINN_WORK_DIR="+t.TempDir())
	t.Run("another has nothing of it in its memory", func(t *testing.T) {
		log := start(t, s, "data")
		for range 3 {
			expect(t, 409, "space_not_opened", "GET", "")
			expect(t, 409, "space_not_opened", "POST", `{"path":"b","dimension":2,"distance":"l2"}`)
			require.Equal(t, before, all())
		}
		require.Equal(t, 1, strings.Count(log.String(), `"muninn.space.not_opened"`), "told once: %s", log.String())
		require.NoError(t, objects.Put(t.Context(), header, bytes.NewReader(kept), int64(len(kept))))
		expect(t, 200, `"a"`, "GET", "")
	})
}
