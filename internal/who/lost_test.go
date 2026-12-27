package who

import (
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// realUsers makes every gate of the world read the published records the way the services do: through the verifier,
// which remembers for some seconds what it read.
func (w *world) realUsers(g *Gate, user string) *credential.Verifier {
	w.t.Helper()
	c := g.Spaces.Cache
	require.NoError(w.t, c.Set(w.t.Context(), testkit.UserEntry(user), `{"v":1}`, 0))
	v := credential.NewVerifier(credential.Config{BaseURL: "https://odin.test", Tenant: w.tenant}, c, w.clock)
	g.Users = v
	delete(w.users.m, user) // the fake has no say any more
	return v
}

// The user is deleted between the look that allows the making and the header, and Heimdall's message was handled by
// then. The verifier still remembers the user: the space goes all the same. Without a message the record alone is
// missing: the making fails, and the header stays.
func TestUserDeleted_WhileTheSpaceIsMade_WithTheRealVerifier(t *testing.T) {
	for _, told := range []bool{true, false} {
		w := newWorld(t)
		u := w.user()
		g := w.gate()
		v := w.realUsers(g, u)
		w.mem.onPut = func(string) {
			w.mem.onPut = nil
			require.NoError(t, g.Spaces.Cache.Del(t.Context(), testkit.UserEntry(u)))
			_, there, err := v.Published(t.Context(), u)
			require.NoError(t, err)
			require.True(t, there, "it is remembered")
			if told {
				require.NoError(t, w.gate().UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": u})))
			}
		}
		_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
		require.Equal(t, !told, w.headed(t, u))
		require.Equal(t, "space_not_found", code(err))
		require.Empty(t, w.mem.under("/v/"))
	}
}

// The user's request after the key was lost: it is refused by name, nothing is written and nothing removed, and the
// admin is told once, whoever asks and however often.
func TestResolve_TheKeyIsLost(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "text")
	id, err := space.NewID(w.tenant, u)
	require.NoError(t, err)
	header := w.mem.objects[id.Key(space.HeaderName)]
	require.NoError(t, w.mem.Delete(t.Context(), id.Key(space.HeaderName)))
	left := w.mem.under("")
	made := len(w.queue.Sent(spaceCreated))
	g := w.gate()
	for range 3 {
		_, err = g.Resolve(t.Context(), signedIn(u), "me", true)
		require.Equal(t, "space_not_opened", code(err))
		require.ElementsMatch(t, left, w.mem.under(""))
	}
	require.Len(t, w.queue.Sent(spaceCreated), made)
	require.Empty(t, w.queue.Sent(sharedDeleted))
	alerts := w.queue.Sent(alertRaised)
	require.Len(t, alerts, 1)
	require.JSONEq(t, `{"key":"muninn.space.not_opened.`+u+`","severity":"critical","data":{"space":"`+u+`"}}`, string(alerts[0].Data))
	require.Zero(t, g.TemplateFailures(), "no template is at fault")
	// A member learns no more than of a user without a space.
	_, err = g.Resolve(t.Context(), member("owner"), u, false)
	require.Equal(t, "space_not_found", code(err))

	w.mem.objects[id.Key(space.HeaderName)] = header
	a, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	require.NoError(t, err)
	n, err := a.Numbers(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, n.Files)
}

// What a deleted user leaves until it is removed is no lost key: nobody is told, and the answer is the usual one.
func TestResolve_TheKeyIsGoneWithTheUser(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "text")
	id, err := space.NewID(w.tenant, u)
	require.NoError(t, err)
	require.NoError(t, w.mem.Delete(t.Context(), id.Key(space.HeaderName)))
	g := w.gate()
	w.realUsers(g, u)
	_, _, err = g.Users.Published(t.Context(), u)
	require.NoError(t, err)
	require.NoError(t, g.Spaces.Cache.Del(t.Context(), testkit.UserEntry(u)))
	_, err = g.Resolve(t.Context(), signedIn(u), "me", true)
	require.Equal(t, "space_not_found", code(err))
	require.Empty(t, w.queue.Sent(alertRaised))
}

// A deleted user is forgotten also as a member: what was asked of others goes, with its reason.
func TestUserDeleted_AlsoWhatTheUserAsked(t *testing.T) {
	w := newWorld(t)
	u, other := w.user(), w.user()
	for _, r := range []domain.AccessRequest{
		{ID: "to", User: u, Member: other}, {ID: "by", User: other, Member: u, Reason: "why I ask"}, {ID: "stays", User: other, Member: "usr_m"},
	} {
		r.State, r.AskedAt = domain.Asked, time.UnixMilli(1)
		_, err := w.consents.Ask(t.Context(), r)
		require.NoError(t, err)
	}
	delete(w.users.m, u)
	require.NoError(t, w.gate().UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": u})))
	require.Len(t, w.consents.rows, 1)
	require.Equal(t, "stays", w.consents.rows[0].ID)
}
