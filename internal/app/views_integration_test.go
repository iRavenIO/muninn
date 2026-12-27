//go:build integration

package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// The sections of the safe on the real table: the statements that write them, and who is shown which. Every section
// here is of memory, which names nothing that a template or a space would have to hold.
func TestViews_OverHTTP(t *testing.T) {
	s := prepare(t)
	stack := testkit.Stack(t)
	store := stack.Cache()
	issuer := testkit.NewIssuer(t, store, clock.System{})
	issuer.Tenant = envOf(s.env, "ODIN_TENANT_ID")

	mine, other, user := ids.New("grp"), ids.New("grp"), ids.New("usr")
	issuer.User(t, user, map[string]any{"groups": []string{mine}})
	groups := cache.Key("heimdall", "groups")
	keepEntry(t, store, groups)
	setEntry(t, store, groups, map[string]any{"v": 1, "groups": []string{mine, other}})
	t.Cleanup(func() { require.NoError(t, store.Del(context.Background(), testkit.UserEntry(user))) })

	s.env = append(s.env, "ODIN_BASE_URL="+issuer.Base, "MUNINN_WORK_DIR="+t.TempDir(),
		"ODIN_HTTP_ADDR="+freeAddress(t), "ODIN_INTERNAL_ADDR="+freeAddress(t))
	s.migrate(t)
	public := envOf(s.env, "ODIN_HTTP_ADDR")
	logs := start(t, s, "store")

	userToken := issuer.Token(t, map[string]any{"sub": user})
	admin := issuer.Token(t, map[string]any{"sub": ids.New("usr"), "role": "owner"})
	call := func(method, path, token, body string, want int) map[string]any {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+public+"/muninn/v1"+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, want, res.StatusCode, "%s %s: %s\n%s", method, path, b, logs.String())
		var out map[string]any
		if len(b) > 0 {
			require.NoError(t, json.Unmarshal(b, &out))
		}
		return out
	}
	add := func(title, visible string) string {
		return call("POST", "/admin/views", admin, `{"title":{"en":"`+title+`"},"kind":"memory","source":{},`+
			`"config":{"kinds":["fact"]},"visible_to":`+visible+`}`, 201)["id"].(string)
	}
	titles := func() []string {
		out := []string{}
		for _, v := range call("GET", "/views", userToken, "", 200)["views"].([]any) {
			out = append(out, v.(map[string]any)["title"].(map[string]any)["en"].(string))
		}
		return out
	}

	all, ours, theirs, none := add("All", `"all"`), add("Ours", `["`+mine+`"]`), add("Theirs", `["`+other+`"]`), add("None", `[]`)
	require.Equal(t, []string{"All", "Ours"}, titles())
	call("GET", "/admin/views", userToken, "", 403)
	call("DELETE", "/admin/views/"+all, userToken, "", 403)
	got := call("GET", "/admin/views/"+none, admin, "", 200)
	require.Equal(t, []any{}, got["visible_to"])
	require.EqualValues(t, 4, got["position"])

	call("POST", "/admin/views/order", admin, `{"ids":["`+ours+`","`+all+`","`+theirs+`","`+none+`"]}`, 200)
	require.Equal(t, []string{"Ours", "All"}, titles())
	got = call("PATCH", "/admin/views/"+all, admin, `{"version":1,"enabled":false,"visible_to":["`+mine+`"]}`, 200)
	require.EqualValues(t, 2, got["version"])
	require.Equal(t, []any{mine}, got["visible_to"])
	call("PATCH", "/admin/views/"+all, admin, `{"version":1,"enabled":true}`, 409)
	require.Equal(t, []string{"Ours"}, titles())
	call("DELETE", "/admin/views/"+ours, admin, "", 204)
	call("GET", "/admin/views/"+ours, admin, "", 404)
	require.Empty(t, titles())
	for range 27 {
		add("More", `[]`)
	}
	got = call("POST", "/admin/views", admin, `{"title":{"en":"31"},"kind":"memory","source":{}}`, 400)
	require.Equal(t, "too_many", got["error"].(map[string]any)["details"].(map[string]any)["reason"])
}
