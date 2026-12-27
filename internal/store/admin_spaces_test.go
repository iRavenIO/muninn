package store

import (
	"strings"
	"testing"

	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

func TestFacts_AlsoInTheTrash(t *testing.T) {
	w := newWorld(t)
	id := w.file("a.md", 0, "one")
	got := w.get(byID(id) + "/facts")
	require.Equal(t, 200, got.status, "%s", got.body)
	listed := w.get(root + "/me/files").json(t)["files"].([]any)[0]
	require.Equal(t, listed, any(got.json(t)), "as the listing gives it")
	require.Equal(t, 200, w.do(w.token, "DELETE", byID(id), nil, "odin-base", "1").status)
	got = w.get(byID(id) + "/facts")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.NotNil(t, got.json(t)["deleted_at"])
	require.Equal(t, "file_not_found", w.get(byID("fil_01ARZ3NDEKTSV4RRFFQ69G5FAV")+"/facts").code(t))
}

func TestAdminSpaces_NumbersOnly(t *testing.T) {
	w := newWorld(t)
	w.file("secret-name.md", 0, "one")
	other := ids.New("usr")
	w.issuer.User(t, other, nil)
	theirs := w.issuer.Token(t, map[string]any{"sub": other})
	for _, p := range []string{"b.md", "c.md"} {
		require.Equal(t, 201, w.do(theirs, "PUT", root+"/me/files/path:"+p, strings.NewReader("0123456789"), "odin-base", "0").status)
	}
	_, admin := w.member("admin")
	list := func(query string) ([]any, any) {
		t.Helper()
		got := w.do(admin, "GET", "/muninn/v1/admin/spaces"+query, nil)
		require.Equal(t, 200, got.status, "%s", got.body)
		require.NotContains(t, string(got.body), "secret-name")
		return got.json(t)["spaces"].([]any), got.json(t)["next_cursor"]
	}
	users := func(rows []any) (out []any) {
		for _, r := range rows {
			out = append(out, r.(map[string]any)["user"])
		}
		return out
	}
	rows, next := list("?sort=bytes")
	require.Equal(t, []any{other, w.user}, users(rows))
	require.Nil(t, next)
	require.EqualValues(t, 2, rows[0].(map[string]any)["files"])
	require.EqualValues(t, 20, rows[0].(map[string]any)["bytes"])
	require.NotNil(t, rows[0].(map[string]any)["changed_at"])
	first, next := list("?sort=files&limit=1")
	require.Equal(t, []any{other}, users(first))
	second, next := list("?sort=files&limit=1&cursor=" + next.(string))
	require.Equal(t, []any{w.user}, users(second))
	require.Nil(t, next)
	require.Equal(t, 400, w.do(admin, "GET", "/muninn/v1/admin/spaces?sort=path", nil).status)
	require.Equal(t, 403, w.do(w.token, "GET", "/muninn/v1/admin/spaces", nil).status)
}
