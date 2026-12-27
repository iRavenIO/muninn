package who

import (
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// After a no, the same member waits a day before the same user is asked again, and no mail leaves meanwhile.
func TestAsk_AfterANo_WaitsADay(t *testing.T) {
	w := newWorld(t)
	w.mode = "consent"
	u := w.user()
	m, g := member("owner"), w.gate()
	r, err := g.Ask(t.Context(), m, u, "first")
	require.NoError(t, err)
	w.clock.Add(time.Hour)
	_, err = g.Answer(t.Context(), signedIn(u), r.ID, false, 0)
	require.NoError(t, err)
	left := func() any {
		t.Helper()
		_, err := w.gate().Ask(t.Context(), m, u, "again")
		var e *errs.Error
		require.ErrorAs(t, err, &e)
		require.Equal(t, "rate_limited", e.Code)
		return e.Details["retry_after"]
	}
	require.Equal(t, 86400, left(), "from the no, not from the asking")
	w.clock.Add(23*time.Hour + 500*time.Millisecond)
	require.Equal(t, 3600, left(), "rounded up")
	require.Len(t, w.queue.Sent("odin.cmd.mail.send"), 1)
	// Another member, and the same member with another user, are not held up.
	_, err = g.Ask(t.Context(), member("owner"), u, "another member")
	require.NoError(t, err)
	_, err = g.Ask(t.Context(), m, w.user(), "another user")
	require.NoError(t, err)
	w.clock.Add(time.Hour)
	again, err := g.Ask(t.Context(), m, u, "a day later")
	require.NoError(t, err)
	require.NotEqual(t, r.ID, again.ID)
	require.Equal(t, domain.Asked, again.State)
}

// A member reads how their own request stands, and nobody else's.
func TestMine_OwnRequestOnly(t *testing.T) {
	w := newWorld(t)
	w.mode = "consent"
	u := w.user()
	m, other, g := member("owner"), member("owner"), w.gate()
	got, left, err := g.Mine(t.Context(), m, u)
	require.NoError(t, err)
	require.Nil(t, got)
	require.Zero(t, left)
	r, err := g.Ask(t.Context(), m, u, "why")
	require.NoError(t, err)
	got, _, err = g.Mine(t.Context(), m, u)
	require.NoError(t, err)
	require.Equal(t, domain.Asked, got.State)
	got, _, err = g.Mine(t.Context(), other, u)
	require.NoError(t, err)
	require.Nil(t, got, "another member's is not shown")
	_, err = g.Answer(t.Context(), signedIn(u), r.ID, false, 0)
	require.NoError(t, err)
	w.clock.Add(time.Hour)
	got, left, err = g.Mine(t.Context(), m, u)
	require.NoError(t, err)
	require.Equal(t, domain.Refused, got.State)
	require.Equal(t, 23*time.Hour, left)
	for _, c := range []credential.Caller{signedIn(u), member("developer")} {
		_, _, err = g.Mine(t.Context(), c, u)
		refused(t, err, "forbidden")
	}
}
