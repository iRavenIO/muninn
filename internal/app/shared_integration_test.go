//go:build integration

package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// The whole store service with its shared spaces. Its way to rqlite goes through a stand-in that can answer as
// rqlite does without a leader; the stack's rqlite is never touched.
func TestShared_WorksWhileRqliteHasNoLeader(t *testing.T) {
	s := prepare(t)
	stack := testkit.Stack(t)
	store := stack.Cache()
	issuer := testkit.NewIssuer(t, store, clock.System{})
	tenant := envOf(s.env, "ODIN_TENANT_ID")
	issuer.Tenant = tenant
	stack.Tenant = tenant
	key, err := sealer.OpenWithTokenFile(stack.Var("ODIN_KEYSERVICE_URL"), stack.KeyServiceTokenFile(), stack.Name())
	require.NoError(t, err)
	secret, err := key.Seal(t.Context(), "odin-muninn-settings", []byte(stack.Var("DEV_OBJECT_STORE_SECRET_KEY")),
		"settings/odin.resource.object_store.secret_key")
	require.NoError(t, err)
	entry := map[string]any{}
	for name, v := range map[string]any{"endpoint": stack.Var("DEV_OBJECT_STORE_ENDPOINT"),
		"region": stack.Var("DEV_OBJECT_STORE_REGION"), "bucket": stack.Var("DEV_OBJECT_STORE_BUCKET"),
		"access_key": stack.Var("DEV_OBJECT_STORE_ACCESS_KEY"), "secret_key": map[string]any{"sealed": secret},
		"path_style": true, "conditional_writes": true} {
		entry["odin.resource.object_store."+name] = map[string]any{"value": v, "version": 1}
	}
	setEntry(t, store, cache.Key("odin", "settings", product), map[string]any{"v": 1, "values": entry})

	group, gone := ids.New("grp"), ids.New("grp")
	record := cache.Key("heimdall", "groups")
	keepEntry(t, store, record)
	setEntry(t, store, record, map[string]any{"v": 1, "groups": []string{group, gone}})
	user := ids.New("usr")
	setEntry(t, store, testkit.UserEntry(user), map[string]any{"v": 1, "role": "", "groups": []string{group, gone}})
	objects := stack.Blob(product)
	var made []string
	t.Cleanup(func() {
		require.NoError(t, store.Del(context.Background(), testkit.UserEntry(user)))
		page, err := objects.List(context.Background(), "", "")
		require.NoError(t, err)
		for _, o := range page {
			require.NoError(t, objects.Delete(context.Background(), o.Key))
		}
		for _, id := range made {
			for _, k := range []string{"head", "size", "shared"} {
				require.NoError(t, store.Del(context.Background(), cache.Key(product, k, id)))
			}
		}
	})

	// One node is enough: it passes a request on to the leader.
	first, _, _ := strings.Cut(stack.Var("ODIN_MUNINN_DB_URL"), ",")
	real, err := url.Parse(first)
	require.NoError(t, err)
	var noLeader atomic.Bool
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: real.Scheme, Host: real.Host})
	standIn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if noLeader.Load() {
			http.Error(w, "leader not found", http.StatusServiceUnavailable)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(standIn.Close)
	through, err := url.Parse(standIn.URL)
	require.NoError(t, err)
	through.User = real.User

	s.env = append(s.env, "ODIN_BASE_URL="+issuer.Base, "MUNINN_WORK_DIR="+t.TempDir(),
		"ODIN_HTTP_ADDR="+freeAddress(t), "ODIN_INTERNAL_ADDR="+freeAddress(t))
	s.migrate(t)
	s.env = append(s.env, "ODIN_MUNINN_DB_URL="+through.String())
	public := envOf(s.env, "ODIN_HTTP_ADDR")
	logs := start(t, s, "store")

	userToken := issuer.Token(t, map[string]any{"sub": user, "groups": []string{group, gone}})
	adminToken := issuer.Token(t, map[string]any{"sub": ids.New("usr"), "role": "admin"})
	call := func(method, path, token, body string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+public+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		var out map[string]any
		if len(b) > 0 {
			require.NoError(t, json.Unmarshal(b, &out), "%s", b)
		}
		return res.StatusCode, out
	}
	const admin = "/muninn/v1/admin/shared"
	add := func(name, rest string) string {
		t.Helper()
		status, got := call("POST", admin, adminToken, `{"name":"`+name+`",`+rest+`}`)
		require.Equal(t, 201, status, "%v\n%s", got, logs.String())
		id := got["id"].(string)
		made = append(made, id)
		return id
	}
	sees := func(id string) int {
		t.Helper()
		status, _ := call("GET", "/muninn/v1/spaces/"+id+"/files", userToken, "")
		return status
	}

	// The statements against a real rqlite.
	kept := add("kept", `"read":"all_users"`)
	narrowed := add("narrowed", `"read":"all_users"`)
	removed := add("removed", `"read":"all_users"`)
	grouped := add("grouped", `"read":["`+gone+`","`+group+`"],"write":["`+gone+`"]`)
	status, got := call("POST", admin, adminToken, `{"name":"kept","read":"all_users"}`)
	require.Equal(t, 409, status, "%v", got)
	status, got = call("PATCH", admin+"/"+kept, adminToken, `{"version":9,"description":"d"}`)
	require.Equal(t, 409, status, "%v", got)
	status, got = call("PATCH", admin+"/"+kept, adminToken, `{"version":1,"description":"d"}`)
	require.Equal(t, 200, status, "%v", got)
	status, got = call("PATCH", admin+"/"+kept, adminToken, `{"version":2,"name":"narrowed"}`)
	require.Equal(t, 409, status, "%v", got)
	status, got = call("GET", admin+"/"+grouped, adminToken, "")
	require.Equal(t, 200, status)
	require.ElementsMatch(t, []any{group, gone}, got["read"])
	for _, id := range []string{kept, narrowed, removed, grouped} {
		require.Equal(t, 200, sees(id))
	}

	// The event of a removed group, over the stack's queue.
	q, err := queue.Open(stack.Var("ODIN_QUEUE_URL"), tenant)
	require.NoError(t, err)
	t.Cleanup(q.Close)
	require.NoError(t, q.Publish(t.Context(), "odin.heimdall.group.deleted", queue.Actor{}, map[string]any{"group": gone}))
	require.Eventually(t, func() bool {
		_, got := call("GET", admin+"/"+grouped, adminToken, "")
		read, _ := got["read"].([]any)
		write, _ := got["write"].([]any)
		return len(read) == 1 && read[0] == group && len(write) == 0
	}, time.Minute, 50*time.Millisecond, "%s", logs)

	// Narrowed and removed while there is a leader, after the copy last looked for a user.
	status, got = call("PATCH", admin+"/"+narrowed, adminToken, `{"version":1,"read":[]}`)
	require.Equal(t, 200, status, "%v", got)
	status, _ = call("DELETE", admin+"/"+removed, adminToken, "")
	require.Equal(t, 204, status)
	status, got = call("GET", admin, adminToken, "")
	require.Equal(t, 200, status)
	require.Len(t, got["spaces"], 3)
	require.Equal(t, 200, sees(grouped))
	taken := add("removed", `"read":"all_users"`) // the name is free again
	require.NotEqual(t, removed, taken)

	noLeader.Store(true)
	require.Equal(t, 200, sees(kept), "%s", logs)
	require.Equal(t, 200, sees(grouped))
	require.NotEqual(t, 200, sees(narrowed), "a narrower list is not passed over")
	require.NotEqual(t, 200, sees(removed))
	require.Equal(t, 503, sees(taken), "what was not read is not guessed")
	status, got = call("GET", "/muninn/v1/spaces", userToken, "")
	require.Equal(t, 200, status, "%v", got)
	listed, err := json.Marshal(got)
	require.NoError(t, err)
	require.Contains(t, string(listed), kept)
	require.NotContains(t, string(listed), narrowed)
	status, got = call("PATCH", admin+"/"+kept, adminToken, `{"version":2,"description":"e"}`)
	require.Equal(t, 503, status, "%v", got)
	status, _ = call("POST", admin, adminToken, `{"name":"later","read":"all_users"}`)
	require.Equal(t, 503, status)

	noLeader.Store(false)
	require.Equal(t, 404, sees(narrowed))
	require.Equal(t, 404, sees(removed))
}

// The statement that writes a shared space counts those that are not removed.
func TestSharedSpaces_Bound(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	table := rqstore.New(s.db, envOf(s.env, "ODIN_TENANT_ID")).SharedSpaces()
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	row := func(n int) domain.SharedRow {
		return domain.SharedRow{SharedSpace: domain.SharedSpace{ID: ids.New(domain.SpacePrefix), Name: "space" + strconv.Itoa(n),
			Version: 1}, CreatedBy: "usr_x", CreatedAt: at, UpdatedAt: at}
	}
	first := row(0)
	require.NoError(t, table.Insert(t.Context(), first))
	for n := 1; n < domain.MaxShared; n++ {
		require.NoError(t, table.Insert(t.Context(), row(n)))
	}
	require.NoError(t, table.Insert(t.Context(), first), "sent twice it finds its own work")
	more := row(domain.MaxShared)
	require.ErrorIs(t, table.Insert(t.Context(), more), domain.ErrTooMany)
	done, err := table.Remove(t.Context(), first.ID, at)
	require.NoError(t, err)
	require.True(t, done)
	require.ErrorIs(t, table.Insert(t.Context(), more), domain.ErrTooMany, "its header is still there")
	require.NoError(t, table.HeaderRemoved(t.Context(), first.ID))
	require.NoError(t, table.Insert(t.Context(), more))
}
