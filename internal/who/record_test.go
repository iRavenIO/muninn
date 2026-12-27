package who

import (
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

const hour = time.Hour

func errCache() error { return errs.New("cache_unavailable") }

func first(asked []string, part string) int {
	return slices.IndexFunc(asked, func(s string) bool { return strings.Contains(s, part) })
}

func records(t *testing.T, w *world, user string) []Record {
	t.Helper()
	r, _, err := w.gate().Records(t.Context(), signedIn(user), "", 200)
	require.NoError(t, err)
	return r
}

func TestRecord_WrittenBeforeContent(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	file := w.filled(u, "the content")
	m := member("owner")
	a, err := w.gate().Resolve(t.Context(), m, u, true)
	require.NoError(t, err)
	require.Empty(t, w.mem.under("/access/"), "deciding opens nothing")
	from := len(w.mem.asked)
	r, err := a.Read(t.Context(), Opening{Route: route, Path: "notes/private.md"})
	require.NoError(t, err)
	require.Len(t, w.mem.under("/access/"), 1, "the record is there before there is a reader")
	body, v, err := r.Open(t.Context(), file, 0)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, "the content", string(got))
	require.Equal(t, 1, v.N)
	asked := w.mem.asked[from:]
	require.Less(t, first(asked, "put u/"+u+"/access/"), first(asked, "/v/"), "%v", asked)

	rec := records(t, w, u)
	require.Len(t, rec, 1)
	require.Equal(t, Record{V: 1, Owner: u, Member: m.User, At: "2026-03-01T12:00:00.000Z", Route: route, File: &file,
		Basis: "logged"}, rec[0])
	sent := w.queue.Sent("odin.muninn.content.opened")
	require.Len(t, sent, 1)
	require.JSONEq(t, `{"space":"`+u+`","member":"`+m.User+`"}`, string(sent[0].Data))

	// The record holds no content and no path, and is encrypted.
	for _, k := range w.mem.under("/access/") {
		require.NotContains(t, string(w.mem.objects[k]), m.User)
	}
	// A record that names one file gives the bytes of no other.
	_, _, err = r.Open(t.Context(), ids.New("fil"), 0)
	require.Error(t, err)
	w.clock.Add(time.Second)
	// A listing names no file and gives no bytes at all.
	list, err := open(w.gate(), m, u, Opening{Route: "GET /x", Query: "search"})
	require.NoError(t, err)
	_, _, err = list.Open(t.Context(), file, 0)
	require.Error(t, err)
	_, err = list.State(t.Context())
	require.NoError(t, err)
	require.Equal(t, "search", *records(t, w, u)[0].Query, "newest first")
}

func TestRecord_WriteFails_NoContent(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	file := w.filled(u, "the content")
	w.mem.failPut = "/access/"
	from := len(w.mem.asked)
	r, err := open(w.gate(), member("owner"), u, Opening{Route: route, File: file})
	require.Equal(t, "store_unavailable", code(err))
	require.Nil(t, r)
	require.Equal(t, -1, first(w.mem.asked[from:], "/v/"))
	require.Empty(t, w.queue.Sent("odin.muninn.content.opened"))
}

func TestRecord_OfAWrongOpening_NoContent(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "x")
	for _, o := range []Opening{{}, {Route: route, File: "notes/private.md"}, {Route: route, Query: "a secret query"}} {
		r, err := open(w.gate(), member("owner"), u, o)
		require.Error(t, err, "%+v", o)
		require.Nil(t, r)
	}
}

func TestRecords_OnlyTheUsersOwnToken_Paged(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "x")
	m := member("owner")
	for range 3 {
		_, err := open(w.gate(), m, u, Opening{Route: route})
		require.NoError(t, err)
		w.clock.Add(time.Second)
	}
	page, next, err := w.gate().Records(t.Context(), signedIn(u), "", 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.Equal(t, "2026-03-01T12:00:02.000Z", page[0].At)
	require.NotEmpty(t, next)
	rest, next, err := w.gate().Records(t.Context(), signedIn(u), next, 2)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	require.Empty(t, next)
	for _, c := range []credential.Caller{ownKey(u, "muninn.user"), actingKey(u, "muninn.user"), app(u, "muninn.user"),
		installationKey("muninn.content.read")} {
		_, _, err := w.gate().Records(t.Context(), c, "", 10)
		require.Equal(t, "forbidden", code(err))
	}
	_, _, err = w.gate().Records(t.Context(), signedIn(u), "../../x", 10)
	require.Equal(t, "invalid_request", code(err))
	// Another user sees their own, which is nothing, and no space is made by looking.
	other := w.user()
	require.Empty(t, records(t, w, other))
	require.Empty(t, w.mem.under(other))
}

func TestMembersAccess_logged(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "x")
	a, err := w.gate().Resolve(t.Context(), member("owner"), u, true)
	require.NoError(t, err)
	require.True(t, a.CanRead() && a.Records() && !a.CanWrite())
	n, err := a.Numbers(t.Context())
	require.NoError(t, err)
	require.Equal(t, Numbers{Kind: "user", Files: 1, Bytes: 1, Head: 1, Limit: 1 << 30, Changed: w.clock.Now()}, n)
}

func TestMembersAccess_consent(t *testing.T) {
	w := newWorld(t)
	w.mode = "consent"
	u := w.user()
	w.filled(u, "x")
	for _, ref := range []string{u, ids.New("usr")} {
		_, err := w.gate().Resolve(t.Context(), member("owner"), ref, true)
		require.Equal(t, "consent_needed", code(err))
	}
	// Numbers need no consent.
	a, err := w.gate().Resolve(t.Context(), member("owner"), u, false)
	require.NoError(t, err)
	require.False(t, a.CanRead())
	// A store of consents that cannot be asked is not a yes.
	w.consents.err = errs.New("store_unavailable")
	_, err = w.gate().Resolve(t.Context(), member("owner"), u, true)
	require.Equal(t, "store_unavailable", code(err))
}

func TestMembersAccess_never(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	file := w.filled(u, "x")
	m, g := member("owner"), w.gate()
	r, err := open(g, m, u, Opening{Route: route, File: file})
	require.NoError(t, err)
	// A changed setting holds for the next request, and for the next look of one that runs.
	for _, mode := range []string{"never", "", "Logged"} {
		w.mode = mode
		_, err = g.Resolve(t.Context(), m, u, true)
		require.Equal(t, "content_closed", code(err), mode)
		_, err = r.State(t.Context())
		require.Equal(t, "content_closed", code(err))
		_, _, err = r.Open(t.Context(), file, 0)
		require.Equal(t, "content_closed", code(err))
	}
	w.mode = "consent"
	_, err = r.State(t.Context())
	require.Equal(t, "consent_needed", code(err))
	// The user is not a member of their own space.
	w.mode = "never"
	_, err = open(w.gate(), signedIn(u), "me", Opening{Route: route})
	require.NoError(t, err)
}

// grant has the member ask and the user say yes, through one copy.
func (w *world) grant(m credential.Caller, user string) domain.AccessRequest {
	w.t.Helper()
	r, err := w.gate().Ask(w.t.Context(), m, user, "a question about your data")
	require.NoError(w.t, err)
	r, err = w.gate().Answer(w.t.Context(), signedIn(user), r.ID, true, w.gate().Hours())
	require.NoError(w.t, err)
	return r
}

func TestConsent_GrantOnlyForThatMember_Expires_EndedEarly(t *testing.T) {
	w := newWorld(t)
	w.mode, w.hours = "consent", 2
	u, other := w.user(), w.user()
	w.filled(u, "x")
	w.filled(other, "x")
	m, m2 := member("owner"), member("owner")
	copies := []*Gate{w.gate(), w.gate()}
	may := func(c credential.Caller, user string) string {
		t.Helper()
		var got []string
		for _, g := range copies {
			_, err := g.Resolve(t.Context(), c, user, true)
			got = append(got, code(err))
		}
		require.Equal(t, got[0], got[1])
		return got[0]
	}
	grant := w.grant(m, u)
	require.Equal(t, w.clock.Now().Add(2*hour), grant.Until)
	require.Equal(t, "", may(m, u))
	require.Equal(t, "consent_needed", may(m2, u), "for that member only")
	require.Equal(t, "consent_needed", may(m, other), "for that space only")
	r, err := open(copies[1], m, u, Opening{Route: route})
	require.NoError(t, err)
	rec := records(t, w, u)
	require.Equal(t, grant.ID, *rec[0].Grant)
	require.Equal(t, "consent", rec[0].Basis)

	w.clock.Add(2*hour - time.Second)
	require.Equal(t, "", may(m, u))
	w.clock.Add(time.Second)
	require.Equal(t, "consent_needed", may(m, u), "until one time")
	_, err = r.State(t.Context())
	require.Equal(t, "consent_needed", code(err))

	// Two grants, and ending one ends what the member has.
	first := w.grant(m, u)
	w.grant(m, u)
	r, err = open(copies[1], m, u, Opening{Route: route})
	require.NoError(t, err)
	require.NoError(t, copies[0].End(t.Context(), signedIn(u), first.ID))
	require.NoError(t, copies[0].End(t.Context(), signedIn(u), first.ID), "a repeat is no fault")
	require.Equal(t, "consent_needed", may(m, u), "at once in every copy")
	_, err = r.State(t.Context())
	require.Equal(t, "consent_needed", code(err))
}

func TestConsent_Requests(t *testing.T) {
	w := newWorld(t)
	w.mode = "consent"
	u, other := w.user(), w.user()
	m := member("owner")
	g := w.gate()
	r, err := g.Ask(t.Context(), m, u, strings.Repeat("é", 500))
	require.NoError(t, err)
	require.Equal(t, domain.Asked, r.State)
	require.Empty(t, w.mem.objects, "asking makes no space")
	again, err := g.Ask(t.Context(), m, u, "again")
	require.NoError(t, err)
	require.Equal(t, r.ID, again.ID, "one open request")
	mails := w.queue.Sent("odin.cmd.mail.send")
	require.Len(t, mails, 1)
	require.Contains(t, string(mails[0].Data), `"template":"draupnir/access_request"`)
	require.Contains(t, string(mails[0].Data), `"link":"https://odin.test/access"`)
	require.Contains(t, string(mails[0].Data), `"user":"`+u+`"`)
	asked := w.queue.Sent("odin.muninn.access.requested")
	require.Len(t, asked, 1)
	require.NotContains(t, string(asked[0].Data), "é")

	for name, c := range map[string]struct {
		caller       credential.Caller
		user, reason string
		want         string
	}{
		"no reason":           {m, u, "", "invalid_request"},
		"too long":            {m, u, strings.Repeat("a", 501), "invalid_request"},
		"oneself":             {credential.Caller{Kind: credential.User, User: u, Role: "owner"}, u, "x", "invalid_request"},
		"no such user":        {m, ids.New("usr"), "x", "space_not_found"},
		"not a user":          {m, "spc_x", "x", "space_not_found"},
		"without the right":   {member("admin"), u, "x", "forbidden"},
		"a user":              {signedIn(other), u, "x", "forbidden"},
		"a key of a member":   {ownKey(m.User, "muninn.content.read"), u, "x", "forbidden"},
		"an application":      {app(m.User, "muninn.content.read"), u, "x", "forbidden"},
		"an installation key": {installationKey("muninn.content.read"), u, "x", "forbidden"},
	} {
		_, err := g.Ask(t.Context(), c.caller, c.user, c.reason)
		require.Equal(t, c.want, code(err), name)
	}
	for mode, want := range map[string]string{"never": "content_closed", "logged": "invalid_request"} {
		w.mode = mode
		_, err := g.Ask(t.Context(), m, u, "x")
		require.Equal(t, want, code(err), mode)
	}
	w.mode = "consent"

	// Only the user's own sign-in answers: no key, no application, no other user.
	for _, c := range []credential.Caller{ownKey(u, "muninn.user"), actingKey(u, "muninn.user"), app(u, "muninn.user"),
		installationKey("muninn.user")} {
		_, err := g.Answer(t.Context(), c, r.ID, true, 24)
		require.Equal(t, "forbidden", code(err))
		require.Equal(t, "forbidden", code(g.End(t.Context(), c, r.ID)))
		_, err = g.Asked(t.Context(), c)
		require.Equal(t, "forbidden", code(err))
	}
	_, err = g.Answer(t.Context(), signedIn(other), r.ID, true, 24)
	require.Equal(t, "not_found", code(err))
	require.Equal(t, "not_found", code(g.End(t.Context(), signedIn(other), r.ID)))

	list, err := g.Asked(t.Context(), signedIn(u))
	require.NoError(t, err)
	require.Len(t, list, 1)
	no, err := g.Answer(t.Context(), signedIn(u), r.ID, false, 0)
	require.NoError(t, err)
	require.Equal(t, domain.Refused, no.State)
	_, err = g.Answer(t.Context(), signedIn(u), r.ID, false, 0)
	require.NoError(t, err, "a repeat is no fault")
	_, err = g.Answer(t.Context(), signedIn(u), r.ID, true, 24)
	require.Equal(t, "version_conflict", code(err), "a no is not turned into a yes")
	_, err = g.Resolve(t.Context(), m, u, true)
	require.Equal(t, "consent_needed", code(err))
	require.Len(t, w.queue.Sent("odin.muninn.access.answered"), 2)
}

func TestConsent_SurvivesEmptiedCache(t *testing.T) {
	w := newWorld(t)
	w.mode = "consent"
	u := w.user()
	w.filled(u, "x")
	m := member("owner")
	grant := w.grant(m, u)
	// Each new copy starts with an empty cache. What a cache could hold of a consent is planted as well.
	g := w.gate()
	_, err := g.Resolve(t.Context(), m, u, true)
	require.NoError(t, err)
	require.NoError(t, g.End(t.Context(), signedIn(u), grant.ID))
	require.NoError(t, g.Spaces.Cache.Set(t.Context(), cache.Key("muninn", "grant", u, m.User), grant.ID, hour))
	_, err = g.Resolve(t.Context(), m, u, true)
	require.Equal(t, "consent_needed", code(err), "a cache entry revives nothing")
}

// A yes holds for the hours the user was shown, or for nothing.
func TestConsent_AnswerNamesTheHours(t *testing.T) {
	w := newWorld(t)
	w.mode, w.hours = "consent", 2
	u := w.user()
	w.filled(u, "x")
	m := member("owner")
	g := w.gate()
	r, err := g.Ask(t.Context(), m, u, "x")
	require.NoError(t, err)

	open := func(name string) {
		t.Helper()
		list, err := g.Asked(t.Context(), signedIn(u))
		require.NoError(t, err)
		require.Equal(t, domain.Asked, list[0].State, name)
		_, err = g.Resolve(t.Context(), m, u, true)
		require.Equal(t, "consent_needed", code(err), name)
		require.Empty(t, w.queue.Sent("odin.muninn.access.answered"), name)
	}
	for _, hours := range []int64{0, -1, 169} {
		_, err := g.Answer(t.Context(), signedIn(u), r.ID, true, hours)
		require.Equal(t, "invalid_request", code(err), hours)
		require.Equal(t, "hours", details(err)["field"], hours)
		open("out of range")
	}
	for _, hours := range []int64{1, 3, 168} {
		_, err := g.Answer(t.Context(), signedIn(u), r.ID, true, hours)
		require.Equal(t, "version_conflict", code(err), hours)
		require.EqualValues(t, 2, details(err)["hours"], hours)
		open("another number")
	}
	// The setting changes after the user was shown the number.
	w.hours = 5
	_, err = g.Answer(t.Context(), signedIn(u), r.ID, true, 2)
	require.EqualValues(t, 5, details(err)["hours"])
	open("changed")

	got, err := g.Answer(t.Context(), signedIn(u), r.ID, true, 5)
	require.NoError(t, err)
	require.Equal(t, w.clock.Now().UTC().Add(5*hour).Truncate(time.Millisecond), got.Until)
	for _, hours := range []int64{0, 5, 7} {
		again, err := g.Answer(t.Context(), signedIn(u), r.ID, true, hours)
		require.NoError(t, err, "a repeated yes is no fault")
		require.Equal(t, got.Until, again.Until)
	}
}

func TestConsent_AnswerHoursAreClamped(t *testing.T) {
	for set, held := range map[int64]int64{-3: 1, 0: 1, 1: 1, 168: 168, 1000: 168} {
		w := newWorld(t)
		w.mode, w.hours = "consent", set
		u := w.user()
		g := w.gate()
		require.Equal(t, held, g.Hours(), set)
		r, err := g.Ask(t.Context(), member("owner"), u, "x")
		require.NoError(t, err)
		if set != held {
			_, err = g.Answer(t.Context(), signedIn(u), r.ID, true, set)
			require.Error(t, err, set)
		}
		got, err := g.Answer(t.Context(), signedIn(u), r.ID, true, held)
		require.NoError(t, err, set)
		require.Equal(t, w.clock.Now().UTC().Add(time.Duration(held)*hour).Truncate(time.Millisecond), got.Until, set)
	}
}
