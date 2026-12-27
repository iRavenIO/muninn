package who

import (
	"slices"
	"testing"

	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

func marked(c credential.Caller) credential.Caller {
	c.OwnApp = true
	return c
}

func TestOwnApp_ReadsWhatIsShared_NeverWrites(t *testing.T) {
	w := newWorld(t)
	u := w.user("grp_a", "grp_w")
	open := w.madeShared(true, nil, []string{"grp_w"})
	closed := w.madeShared(false, []string{"grp_a"}, []string{"grp_a", "grp_w"})
	left := w.madeShared(false, []string{"grp_left"}, nil)
	later := w.madeShared(false, []string{"grp_w"}, nil)
	in := func(user string, groups []string, scopes ...string) credential.Caller {
		c := app(user, scopes...)
		c.Groups = groups
		return c
	}
	groups := []string{"grp_a", "grp_left"} // grp_left was left since, and grp_w joined
	ours := marked(in(u, groups, "muninn.user"))
	noScope := marked(in(u, groups, "openid", "muninn.shared.read", "muninn.shared.write"))
	gone := marked(in(ids.New("usr"), groups, "muninn.user"))
	noUser := marked(in("", groups, "muninn.user"))
	withRole := marked(in(u, nil, "muninn.user")) // no token gives this
	withRole.Role = "owner"

	for _, c := range []struct {
		name   string
		caller credential.Caller
		reads  []string
	}{
		{"marked", ours, []string{open, closed}},
		{"not marked", in(u, groups, "muninn.user"), nil},
		{"marked, without the scope", noScope, nil},
		{"marked, no published record", gone, nil},
		{"marked, no user", noUser, nil},
		{"marked, with a role", withRole, []string{open}},
	} {
		listed := []string{}
		list, err := w.gate().List(t.Context(), c.caller)
		require.NoError(t, err, c.name)
		for _, l := range list {
			if l.Kind == "shared" {
				require.True(t, l.Read && !l.Write, c.name)
				listed = append(listed, l.ID)
			}
		}
		require.ElementsMatch(t, c.reads, listed, c.name)
		for _, id := range []string{open, closed, left, later} {
			a, err := w.gate().Resolve(t.Context(), c.caller, id, true)
			if !slices.Contains(c.reads, id) {
				require.Equal(t, "space_not_found", code(err), c.name)
				continue
			}
			require.NoError(t, err, c.name)
			_, err = a.Read(t.Context(), Opening{Route: route})
			require.NoError(t, err, c.name)
			_, err = a.Write()
			require.Equal(t, "forbidden", code(err), c.name)
		}
	}
	// The mark opens no other user's space, whatever else the caller holds.
	other := w.user()
	w.filled(other, "x")
	for _, content := range []bool{true, false} {
		_, err := w.gate().Resolve(t.Context(), withRole, other, content)
		require.Equal(t, "space_not_found", code(err))
	}
}
