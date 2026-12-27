package store

import (
	"io"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

const admin = "/muninn/v1/admin/shared"

// managed is a world whose shared spaces can be changed.
func managed(t *testing.T) (*world, *whotest.Groups) {
	w := newWorld(t)
	table, groups := &whotest.Table{}, &whotest.Groups{}
	w.gate.Table, w.gate.Shared, w.gate.Groups = table, table, groups
	return w, groups
}

func js(s string) io.Reader { return strings.NewReader(s) }

func TestAdminShared(t *testing.T) {
	w, groups := managed(t)
	group := ids.New("grp")
	groups.Set(group)
	who, token := w.member("admin")

	made := w.do(token, "POST", admin, js(`{"name":"docs","description":"d","read":["`+group+`"],"write":["`+group+`"]}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	row := made.json(t)
	id := row["id"].(string)
	require.Equal(t, []any{group}, row["read"])
	require.Equal(t, []any{group}, row["write"])
	require.Equal(t, "d", row["description"])
	require.Equal(t, "ready", row["state"])
	require.Equal(t, who, row["created_by"])
	require.EqualValues(t, 1, row["version"])
	require.Nil(t, row["template_id"])
	require.Equal(t, 200, w.do(token, "GET", "/muninn/v1/spaces/"+id, nil).status, "the space is there")

	got := w.do(token, "GET", admin, nil)
	require.Equal(t, 200, got.status)
	require.Len(t, got.json(t)["spaces"], 1)
	require.Equal(t, "docs", w.do(token, "GET", admin+"/"+id, nil).json(t)["name"])

	got = w.do(token, "PATCH", admin+"/"+id, js(`{"version":1,"read":"all_users"}`))
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, "all_users", got.json(t)["read"])
	require.EqualValues(t, 2, got.json(t)["version"])
	require.Equal(t, []any{group}, got.json(t)["write"], "what is not said stays")

	got = w.do(token, "PATCH", admin+"/"+id, js(`{"version":1,"name":"x"}`))
	require.Equal(t, 409, got.status)
	require.Equal(t, "version_conflict", got.code(t))
	require.EqualValues(t, 2, got.detail(t, "version"))
	got = w.do(token, "POST", admin, js(`{"name":"docs","read":"all_users"}`))
	require.Equal(t, 409, got.status, "%s", got.body)
	require.Equal(t, "taken", got.detail(t, "reason"))

	stranger := ids.New("grp")
	got = w.do(token, "POST", admin, js(`{"name":"y","read":["`+stranger+`"]}`))
	require.Equal(t, 400, got.status)
	require.Equal(t, []any{stranger}, got.detail(t, "groups"))
	for _, bad := range []string{`{}`, `{"name":"y"}`, `{"name":"y","read":"everyone"}`, `{"name":"y","read":1}`,
		`{"name":"y","read":"all_users","write":"all_users"}`, `{"name":"y","read":"all_users","template_id":"tpl_x"}`,
		`{"name":"y","read":"all_users","other":1}`, `nonsense`} {
		got = w.do(token, "POST", admin, js(bad))
		require.Equal(t, 400, got.status, "%s: %s", bad, got.body)
	}
	require.Equal(t, 400, w.do(token, "PATCH", admin+"/"+id, js(`{"name":"z"}`)).status, "a change needs the version")
	groups.Forget()
	got = w.do(token, "POST", admin, js(`{"name":"y","read":["`+group+`"]}`))
	require.Equal(t, 503, got.status)
	require.Equal(t, "store_unavailable", got.code(t))
	require.Equal(t, 201, w.do(token, "POST", admin, js(`{"name":"y","read":"all_users"}`)).status)

	require.Equal(t, 204, w.do(token, "DELETE", admin+"/"+id, nil).status)
	require.Equal(t, "space_not_found", w.do(token, "GET", admin+"/"+id, nil).code(t))
	require.Equal(t, "space_not_found", w.do(token, "GET", "/muninn/v1/spaces/"+id+"/files", nil).code(t))
}

func TestAdminShared_WhoMay(t *testing.T) {
	w, _ := managed(t)
	_, owner := w.member("owner")
	made := w.do(owner, "POST", admin, js(`{"name":"s","read":"all_users"}`))
	require.Equal(t, 201, made.status, "%s", made.body)
	id := made.json(t)["id"].(string)
	_, developer := w.member("developer")
	_, reader := w.member("reader")
	_, boss := w.member("admin")
	app := w.issuer.AppToken(t, map[string]any{"sub": w.user}, "muninn.user")
	for name, c := range map[string]struct {
		token         string
		read, changes bool
	}{
		"owner": {owner, true, true}, "admin": {boss, true, true}, "developer": {developer, true, false},
		"reader": {reader, true, false}, "a user": {w.token, false, false}, "an application": {app, false, false},
		"a key that manages": {w.issuer.Key(t, "muninn.shared.manage"), false, true},
		"a key that reads":   {w.issuer.Key(t, "muninn.spaces.read"), true, false},
		"a key of the files": {w.issuer.Key(t, "muninn.shared.read", "muninn.shared.write"), false, false},
		"a user's own key":   {w.issuer.KeyWith(t, map[string]any{"user": w.user}, "muninn.user"), false, false},
	} {
		for _, path := range []string{admin, admin + "/" + id} {
			require.Equal(t, c.read, w.do(c.token, "GET", path, nil).status == 200, "%s %s", name, path)
		}
		if !c.changes {
			require.Equal(t, 403, w.do(c.token, "POST", admin, js(`{"name":"n","read":"all_users"}`)).status, name)
			require.Equal(t, 403, w.do(c.token, "PATCH", admin+"/"+id, js(`{"version":1}`)).status, name)
			require.Equal(t, 403, w.do(c.token, "DELETE", admin+"/"+id, nil).status, name)
		} else {
			got := w.do(c.token, "POST", admin, js(`{"name":"by `+name+`","read":"all_users"}`))
			require.Equal(t, 201, got.status, "%s: %s", name, got.body)
			require.Equal(t, 204, w.do(c.token, "DELETE", admin+"/"+got.json(t)["id"].(string), nil).status, name)
		}
	}
}
