//go:build integration

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/rq"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
)

type reply struct {
	status int
	body   []byte
}

func (r reply) get(t *testing.T, name string) any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(r.body, &m), "%s", r.body)
	return m[name]
}

// keyed is the service store on the stack, called by one admin with Idempotency-Keys.
type keyed struct {
	*setup
	t                   *testing.T
	cache               cache.Client
	public, user, admin string
	token               string
	objects             *blob.Store
	// twice sends every write to rqlite two times and gives the second answer, as after an answer that was lost.
	twice atomic.Bool
}

func newKeyed(t *testing.T) *keyed {
	t.Helper()
	s := prepare(t)
	stack := testkit.Stack(t)
	k := &keyed{setup: s, t: t, cache: stack.Cache(), user: ids.New("usr"), admin: ids.New("usr")}
	issuer := testkit.NewIssuer(t, k.cache, clock.System{})
	issuer.Tenant = envOf(s.env, "ODIN_TENANT_ID")
	stack.Tenant = issuer.Tenant
	key, err := sealer.OpenWithTokenFile(stack.Var("ODIN_KEYSERVICE_URL"), stack.KeyServiceTokenFile(), stack.Name())
	require.NoError(t, err)
	secret, err := key.Seal(t.Context(), "odin-muninn-settings", []byte(stack.Var("DEV_OBJECT_STORE_SECRET_KEY")),
		"settings/odin.resource.object_store.secret_key")
	require.NoError(t, err)
	entry := map[string]any{"muninn.members.access": map[string]any{"value": "consent", "version": 1}}
	for name, v := range map[string]any{"endpoint": stack.Var("DEV_OBJECT_STORE_ENDPOINT"),
		"region": stack.Var("DEV_OBJECT_STORE_REGION"), "bucket": stack.Var("DEV_OBJECT_STORE_BUCKET"),
		"access_key": stack.Var("DEV_OBJECT_STORE_ACCESS_KEY"), "secret_key": map[string]any{"sealed": secret},
		"path_style": true, "conditional_writes": true} {
		entry["odin.resource.object_store."+name] = map[string]any{"value": v, "version": 1}
	}
	setEntry(t, k.cache, cache.Key("odin", "settings", product), map[string]any{"v": 1, "values": entry})
	issuer.User(t, k.user, nil)
	k.objects = stack.Blob(product)
	t.Cleanup(func() {
		require.NoError(t, k.cache.Del(context.Background(), testkit.UserEntry(k.user)))
		page, err := k.objects.List(context.Background(), "", "")
		require.NoError(t, err)
		for _, o := range page {
			require.NoError(t, k.objects.Delete(context.Background(), o.Key))
		}
	})

	// The setting names every node. One is enough here: it passes a write on to the leader.
	real, _, _ := strings.Cut(stack.Var("ODIN_MUNINN_DB_URL"), ",")
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		times := 1
		if k.twice.Load() && strings.Contains(r.URL.Path, "execute") {
			times = 2
		}
		for i := range times {
			req, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimSuffix(real, "/")+r.URL.RequestURI(), bytes.NewReader(body))
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			req.Header = r.Header.Clone()
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if i == times-1 {
				w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
				w.WriteHeader(res.StatusCode)
				_, _ = io.Copy(w, res.Body)
			} else {
				_, _ = io.Copy(io.Discard, res.Body)
			}
			_ = res.Body.Close()
		}
	}))
	t.Cleanup(front.Close)
	s.env = append(s.env, "ODIN_BASE_URL="+issuer.Base, "MUNINN_WORK_DIR="+t.TempDir(),
		"ODIN_HTTP_ADDR="+freeAddress(t), "ODIN_INTERNAL_ADDR="+freeAddress(t))
	s.migrate(t)
	s.env = append(s.env, "ODIN_MUNINN_DB_URL="+front.URL)
	k.public = envOf(s.env, "ODIN_HTTP_ADDR")
	start(t, s, "store")
	k.token = issuer.Token(t, map[string]any{"sub": k.admin, "role": "owner"})
	return k
}

func (k *keyed) ask(method, path, body, key string) reply {
	k.t.Helper()
	req, err := http.NewRequest(method, "http://"+k.public+"/muninn/v1"+path, strings.NewReader(body))
	require.NoError(k.t, err)
	req.Header.Set("Authorization", "Bearer "+k.token)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(k.t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(k.t, err)
	return reply{res.StatusCode, b}
}

func (k *keyed) post(path, body, key string) reply {
	k.t.Helper()
	return k.ask("POST", path, body, key)
}

func (k *keyed) made(path, body, key string) string {
	k.t.Helper()
	got := k.post(path, body, key)
	require.Equal(k.t, 201, got.status, "%s: %s", path, got.body)
	id, _ := got.get(k.t, "id").(string)
	return id
}

func (k *keyed) sql(sql string, args ...any) {
	k.t.Helper()
	_, err := k.db.Exec(k.t.Context(), rq.Stmt{SQL: sql, Args: args})
	require.NoError(k.t, err)
}

func (k *keyed) count(from string, args ...any) (n int) {
	k.t.Helper()
	require.NoError(k.t, k.db.QueryOne(k.t.Context(), rq.Strong, rq.Stmt{SQL: "SELECT count(*) FROM " + from, Args: args}, &n))
	return n
}

// place is where the cache says that the key was used.
func (k *keyed) place(key string) string {
	sum := sha256.Sum256([]byte(key))
	return cache.Key(product, "idem", k.admin, hex.EncodeToString(sum[:]))
}

// lose takes the key out of the cache, where its answer has to be.
func (k *keyed) lose(key string) {
	k.t.Helper()
	_, there, err := k.cache.Get(k.t.Context(), k.place(key))
	require.NoError(k.t, err)
	require.True(k.t, there, "the cache does not have the answer of %s", key)
	require.NoError(k.t, k.cache.Del(k.t.Context(), k.place(key)))
}

// broke leaves a key as a service that stopped between the write and the answer, a minute ago.
func (k *keyed) broke(key string) {
	k.t.Helper()
	// An answer that came from the table is not put back into the cache, so it need not be there.
	require.NoError(k.t, k.cache.Del(k.t.Context(), k.place(key)))
	sum := sha256.Sum256([]byte(k.admin + "\n" + key))
	place := hex.EncodeToString(sum[:])
	require.Equal(k.t, 1, k.count(answered+"place = ?", place), "the table does not have the answer of %s", key)
	k.sql("UPDATE muninn_request_key SET answer = NULL, claimed_until = 0 WHERE place = ?", place)
}

const (
	aView    = `{"title":{"en":"a"},"kind":"memory","source":{},"config":{"kinds":["fact"]},"visible_to":"all"}`
	answered = "muninn_request_key WHERE answer IS NOT NULL AND "
	// Ended and not deleted: the deletion of the account finds the answers by these rows.
	endRequests = "UPDATE muninn_access_request SET state = 'ended'"
)

// Each route that makes something in a table, on the service itself, the real rqlite and the real cache.
func TestOnce_RoutesOfTheTables(t *testing.T) {
	k := newKeyed(t)
	template := k.made("/admin/templates", `{"name":"t","for":"user","items":[]}`, "")
	asks := "/spaces/" + k.user + "/access/requests"
	routes := []struct{ name, path, body, table string }{
		{"request", asks, `{"reason":"why"}`, "muninn_access_request"},
		{"view", "/admin/views", aView, "muninn_view"},
		{"shared", "/admin/shared", `{"name":"a%","read":[]}`, "muninn_shared_space"},
		{"template", "/admin/templates", `{"name":"a%","for":"user","items":[]}`, "muninn_template"},
		{"version", "/admin/templates/" + template + "/versions", `{"steps":[{"step":"note","path":"b.md","text":"x"}]}`, "muninn_template_version"},
	}
	for _, twice := range []string{"once", "twice"} {
		for _, r := range routes {
			t.Run(r.name+"_"+twice, func(t *testing.T) {
				if twice == "twice" && (r.name == "request" || r.name == "version") {
					// The first of these is still open, and there is one at a time.
					k.sql(map[string]string{"request": endRequests, "version": "DELETE FROM muninn_template_version WHERE state = 'draft'"}[r.name])
				}
				k.twice.Store(twice == "twice")
				defer k.twice.Store(false)
				key, body := r.name+twice, strings.ReplaceAll(r.body, "%", twice)
				before := k.count(r.table)
				first := k.post(r.path, body, key)
				require.Equal(t, 201, first.status, "%s", first.body)
				require.Equal(t, before+1, k.count(r.table))
				k.lose(key)
				again := k.post(r.path, body, key)
				require.Equal(t, 201, again.status, "%s", again.body)
				require.Equal(t, string(first.body), string(again.body))
				k.broke(key)
				again = k.post(r.path, body, key)
				require.Equal(t, 201, again.status, "%s", again.body)
				require.JSONEq(t, string(first.body), string(again.body))
				require.Equal(t, before+1, k.count(r.table), "a second one was made")
				k.lose(key)
				require.Equal(t, 409, k.post(r.path, body+" ", key).status, "another request")
			})
		}
	}

	// A template's steps are in no answer that is kept.
	t.Run("version_without_its_steps", func(t *testing.T) {
		path := "/admin/templates/" + k.made("/admin/templates", `{"name":"steps","for":"user","items":[]}`, "") + "/versions"
		got := k.post(path, `{"steps":[{"step":"note","path":"inside.md","text":"x"}]}`, "steps")
		require.Equal(t, 201, got.status, "%s", got.body)
		require.NotContains(t, string(got.body), "inside")
		require.Contains(t, string(k.ask("GET", path, "", "").body), "inside")
	})

	// half is a space that key 1 began and key 2 finished. The sweep of the service finishes such a space too when it is
	// old enough: if it comes first, another space is taken.
	half := func(t *testing.T, base string) (id, name, body string) {
		for i := range 5 {
			name = base + strconv.Itoa(i)
			id = k.made("/admin/shared", `{"name":"`+name+`","read":[]}`, name+"_1")
			k.sql("UPDATE muninn_shared_space SET state = 'making', updated_at = updated_at + 3600000 WHERE id = ?", id)
			body = `{"name":"` + name + `","read":[],"description":"private words"}`
			got := k.post("/admin/shared", body, name+"_2")
			require.Equal(t, 503, got.status, "it may still be under way, and that is no answer to keep: %s", got.body)
			k.sql("UPDATE muninn_shared_space SET updated_at = updated_at - 3660000 WHERE id = ?", id)
			if got = k.post("/admin/shared", body, name+"_2"); got.status == 201 {
				require.Equal(t, id, got.get(t, "id"))
				return id, name, body
			}
			require.Equal(t, 409, got.status, "%s", got.body)
			require.Equal(t, 1, k.count("muninn_shared_space WHERE state = 'ready' AND version = 1 AND id = ?", id), "only the sweep may come first")
		}
		t.Fatal("the sweep came first five times")
		return "", "", ""
	}
	t.Run("half_made_space_is_finished", func(t *testing.T) {
		id := k.made("/admin/shared", `{"name":"half","read":[]}`, "half")
		sid, err := space.NewID(envOf(k.env, "ODIN_TENANT_ID"), id)
		require.NoError(t, err)
		header := sid.Key(space.HeaderName)
		there := func() bool {
			page, err := k.objects.List(t.Context(), header, "")
			require.NoError(t, err)
			return slices.ContainsFunc(page, func(o blob.Object) bool { return o.Key == header })
		}
		require.True(t, there())
		k.broke("half")
		// Too young for the sweep, so that nothing but the repeat finishes it.
		k.sql("UPDATE muninn_shared_space SET state = 'making', updated_at = updated_at + 3600000 WHERE id = ?", id)
		require.NoError(t, k.objects.Delete(t.Context(), header))
		require.False(t, there())
		require.Equal(t, id, k.made("/admin/shared", `{"name":"half","read":[]}`, "half"))
		require.True(t, there())
		require.Equal(t, 1, k.count("muninn_shared_space WHERE state = 'ready' AND id = ?", id))
	})
	t.Run("space_taken_over", func(t *testing.T) {
		id, name, body := half(t, "over")
		k.broke(name + "_2")
		require.Equal(t, id, k.made("/admin/shared", body, name+"_2"))
		k.broke(name + "_1")
		require.Equal(t, id, k.made("/admin/shared", `{"name":"`+name+`","read":[]}`, name+"_1"), "the first one knows it as well")
		k.broke(name + "_2")
		require.Equal(t, 204, k.ask("DELETE", "/admin/shared/"+id, "", "").status)
		require.Equal(t, 404, k.post("/admin/shared", body, name+"_2").status, "it is not made again")
	})
	t.Run("deletion_of_a_space_takes_the_answers", func(t *testing.T) {
		id, name, body := half(t, "gone")
		require.Equal(t, 2, k.count(answered+"made LIKE ? || '%'", id))
		rows := k.count("muninn_shared_space")
		require.Equal(t, 204, k.ask("DELETE", "/admin/shared/"+id, "", "").status)
		left, _, err := k.cache.Get(t.Context(), k.place(name+"_2"))
		require.NoError(t, err)
		require.NotContains(t, left, name, "the cache has the answer")
		require.Zero(t, k.count(answered+"made LIKE ? || '%'", id))
		k.lose(name + "_2")
		require.Equal(t, 404, k.post("/admin/shared", body, name+"_2").status)
		require.Equal(t, rows, k.count("muninn_shared_space"))
	})

	t.Run("deletion_of_a_template_or_a_section_takes_the_answers", func(t *testing.T) {
		for path, body := range map[string]string{"/admin/templates": `{"name":"gone","for":"user","items":[]}`, "/admin/views": aView} {
			id := k.made(path, body, "gone"+path)
			require.Equal(t, 1, k.count(answered+"made = ?", id))
			require.Equal(t, 204, k.ask("DELETE", path+"/"+id, "", "").status)
			require.Zero(t, k.count(answered+"made = ?", id))
			require.Equal(t, 1, k.count("muninn_request_key WHERE made = ?", id), "a repeat makes nothing")
		}
	})

	t.Run("nothing_made", func(t *testing.T) {
		k.sql(endRequests)
		open := k.made(asks, `{"reason":"one"}`, "open1")
		require.Equal(t, open, k.made(asks, `{"reason":"two"}`, "open2"))
		require.Equal(t, 2, k.count("muninn_request_key WHERE made = ?", open), "both name the open one")
		for k.count("muninn_view") < domain.MaxViews {
			k.made("/admin/views", aView, "")
		}
		nothing := k.count("muninn_request_key WHERE made = ''")
		require.Equal(t, 400, k.post("/admin/views", aView, "full").status)
		require.Equal(t, nothing+1, k.count("muninn_request_key WHERE made = ''"))
	})
	// The answers are the admin's, and tell of the user.
	t.Run("deletion_of_an_account_takes_the_answers", func(t *testing.T) {
		require.NotZero(t, k.count(answered+"made LIKE 'grt%'"))
		require.NoError(t, rqstore.New(k.db, envOf(k.env, "ODIN_TENANT_ID")).Forget(t.Context(), k.user))
		require.Zero(t, k.count(answered+"made LIKE 'grt%'"))
		require.Zero(t, k.count("muninn_access_request"))
		require.NotZero(t, k.count(answered+"made LIKE 'tpl%'"), "the others stay")
	})
}
