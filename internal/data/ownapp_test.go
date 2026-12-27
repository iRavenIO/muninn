package data

import (
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// Neither the application of the installation's own nor a stranger's writes a shared space by a route of the data.
func TestRoutes_Shared_OwnApp(t *testing.T) {
	w := newWorld(t)
	user, id := ids.New("usr"), ids.New("spc")
	w.issuer.User(t, user, map[string]any{"groups": []string{"grp_a"}})
	w.shared[id] = domain.SharedSpace{ID: id, Name: "s", Everyone: true, Write: []string{"grp_a"}}
	w.make(id)
	token := func(claims map[string]any) string {
		claims["sub"], claims["groups"] = user, []string{"grp_a"}
		return w.issuer.AppToken(t, claims, "muninn.user")
	}
	const item = `{"items":[{"id":"a","vector":[1,0]}]}`
	refused := func(token, code string) {
		t.Helper()
		for _, c := range [][3]string{
			{"POST", "/sql/exec", `{"file":"path:t.db","base":1,"statements":[{"sql":"CREATE TABLE t (a)"}]}`},
			{"POST", "/sql/create", `{"path":"t.db","statements":["CREATE TABLE t (a)"]}`},
			{"POST", "/collections", `{"path":"c","dimension":2,"distance":"cosine"}`},
			{"POST", "/collections/path:c/items", item},
			{"DELETE", "/collections/path:c/items", `{"ids":["a"]}`},
			{"DELETE", "/collections/path:c", `{}`},
			{"POST", "/memory", `{"text":"x"}`},
			{"PATCH", "/memory/" + ids.New("fil"), `{"text":"x"}`},
			{"DELETE", "/memory/" + ids.New("fil"), ""},
		} {
			got := w.do(token, c[0], id+c[1], c[2], "Idempotency-Key", ids.New("req"))
			require.Equal(t, code, got.said(t), "%s %s", c[0], c[1])
		}
	}
	refused(token(map[string]any{}), "space_not_found")
	ours := token(map[string]any{"own_app": true})
	refused(ours, "forbidden")
	got := w.do(ours, "GET", id+"/collections", "")
	require.Equal(t, 200, got.status, "%s", got.body)
}
