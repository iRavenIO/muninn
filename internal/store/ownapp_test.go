package store

import (
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// An application of the installation's own reads the shared spaces of its user by every reading route, and writes none.
func TestRoutes_Shared_OwnApp(t *testing.T) {
	w := newWorld(t)
	user := ids.New("usr")
	w.issuer.User(t, user, map[string]any{"groups": []string{"grp_a"}})
	made := func(s domain.SharedSpace) string {
		s.ID = ids.New("spc")
		s.Name = s.ID
		w.shared.m[s.ID] = s
		sid, err := space.NewID(w.tenant, s.ID)
		require.NoError(t, err)
		_, err = w.gate.Creator.Create(t.Context(), sid)
		require.NoError(t, err)
		return s.ID
	}
	open := made(domain.SharedSpace{Everyone: true, Write: []string{"grp_a"}})
	left := made(domain.SharedSpace{Read: []string{"grp_left"}})
	_, dev := w.member("developer")
	files := map[string]string{}
	for _, id := range []string{open, left} {
		got := w.do(dev, "PUT", root+"/"+id+"/files/path:x", strings.NewReader("text"), "odin-base", "0")
		require.Equal(t, 201, got.status, "%s", got.body)
		files[id] = got.json(t)["file"].(map[string]any)["id"].(string)
	}
	token := func(claims map[string]any) string {
		claims["sub"], claims["groups"] = user, []string{"grp_a", "grp_left"}
		return w.issuer.AppToken(t, claims, "muninn.user")
	}
	type call struct{ method, address, body string }
	reads := func(id string) []call {
		f := files[id]
		return []call{{"GET", "", ""}, {"GET", "/files", ""}, {"GET", "/files/" + f, ""}, {"GET", "/files/path:x", ""},
			{"GET", "/files/" + f + "?version=1", ""}, {"GET", "/files/" + f + "/versions", ""}, {"GET", "/changes?after=0", ""},
			{"GET", "/export", ""}, {"GET", "/refs/" + f + "/out", ""}, {"GET", "/refs/" + f + "/in", ""}, {"GET", "/refs/open", ""}}
	}
	writes := func(id string) []call {
		f := files[id]
		return []call{{"PUT", "/files/path:x", "y"}, {"PUT", "/files/path:new", "y"}, {"DELETE", "/files/" + f, ""},
			{"DELETE", "/files/" + f + "?purge=true", ""}, {"POST", "/files/" + f + "/move", `{"path":"b","base":1}`},
			{"POST", "/files/" + f + "/restore", `{"base":1}`}, {"POST", "/commits", ""}}
	}
	do := func(token, id string, c call) answer {
		return w.do(token, c.method, root+"/"+id+c.address, strings.NewReader(c.body), "odin-base", "1", "Content-Type", "application/json")
	}
	listed := func(token string) string { return string(w.do(token, "GET", root, nil).body) }

	stranger := token(map[string]any{})
	for _, id := range []string{open, left} {
		for _, c := range append(reads(id), writes(id)...) {
			require.Equal(t, "space_not_found", do(stranger, id, c).code(t), "%s %s", c.method, c.address)
		}
		require.NotContains(t, listed(stranger), id)
	}

	ours := token(map[string]any{"own_app": true})
	require.Contains(t, listed(ours), open)
	require.NotContains(t, listed(ours), left)
	for _, c := range reads(open) {
		got := do(ours, open, c)
		require.Equal(t, 200, got.status, "%s %s %s", c.method, c.address, got.body)
	}
	require.Equal(t, "text", string(do(ours, open, call{"GET", "/files/path:x", ""}).body))
	for _, c := range writes(open) {
		require.Equal(t, "forbidden", do(ours, open, c).code(t), "%s %s", c.method, c.address)
	}
	for _, c := range append(reads(left), writes(left)...) {
		require.Equal(t, "space_not_found", do(ours, left, c).code(t), "%s %s", c.method, c.address)
	}
	require.Equal(t, "text", string(do(dev, open, call{"GET", "/files/path:x", ""}).body))
	// The person's own space is whole, as for any application with the scope.
	require.Equal(t, 201, w.do(ours, "PUT", at("mine"), strings.NewReader("x"), "odin-base", "0").status)
}
