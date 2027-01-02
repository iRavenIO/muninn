package who

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// sharedWorld is a world whose shared spaces are in a table that can be changed.
type sharedWorld struct {
	*world
	table  *whotest.Table
	groups *whotest.Groups
	g      *Gate
	admin  credential.Caller
	a, b   string // two groups that are there
}

func newShared(t *testing.T) *sharedWorld {
	t.Helper()
	w := &sharedWorld{world: newWorld(t), table: &whotest.Table{}, groups: &whotest.Groups{}, admin: member("admin"),
		a: ids.New("grp"), b: ids.New("grp")}
	w.groups.Set(w.a, w.b)
	w.g = w.gate()
	w.g.Table, w.g.Shared, w.g.Groups = w.table, w.table, w.groups
	return w
}

func named(name string, everyone bool, read, write []string) domain.SharedRequest {
	if read == nil {
		read = []string{}
	}
	if write == nil {
		write = []string{}
	}
	return domain.SharedRequest{Name: &name, Everyone: &everyone, Read: &read, Write: &write}
}

func (w *sharedWorld) add(r domain.SharedRequest) domain.SharedRow {
	w.t.Helper()
	got, err := w.g.AddShared(w.t.Context(), w.admin, r)
	require.NoError(w.t, err)
	return got
}

// may says what a caller may do with a space: nothing, read, or write.
func (w *sharedWorld) may(c credential.Caller, space string) string {
	w.t.Helper()
	a, err := w.g.Resolve(w.t.Context(), c, space, true)
	if errs.Is(err, "space_not_found") {
		return ""
	}
	require.NoError(w.t, err)
	if a.CanWrite() {
		return "write"
	}
	return "read"
}

func refused(t *testing.T, err error, code string) map[string]any {
	t.Helper()
	var e *errs.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, code, e.Code, "%v", e.Details)
	return e.Details
}

func TestShared_UsersByGroups(t *testing.T) {
	w := newShared(t)
	open := w.add(named("open", true, nil, []string{w.a})).ID
	closed := w.add(named("closed", false, []string{w.a, w.b}, []string{w.a})).ID
	nobody := w.add(named("nobody", false, nil, nil)).ID
	for name, c := range map[string]struct {
		groups       []string
		open, closed string
	}{
		"no group": {nil, "read", ""}, "a": {[]string{w.a}, "write", "write"}, "b": {[]string{w.b}, "read", "read"},
		"another": {[]string{ids.New("grp")}, "read", ""},
	} {
		caller := signedIn(w.user(c.groups...), c.groups...)
		require.Equal(t, c.open, w.may(caller, open), name)
		require.Equal(t, c.closed, w.may(caller, closed), name)
		require.Empty(t, w.may(caller, nobody), name)
	}
}

func TestShared_MembersByRole(t *testing.T) {
	w := newShared(t)
	id := w.add(named("s", false, nil, nil)).ID
	for role, want := range map[string]string{"reader": "read", "developer": "write", "admin": "write", "owner": "write"} {
		require.Equal(t, want, w.may(member(role), id), role)
	}
}

// A manager has no right about a space, and loses nothing that their groups give.
func TestShared_ManagerByGroups(t *testing.T) {
	w := newShared(t)
	theirs := w.add(named("theirs", false, []string{w.a}, []string{w.a})).ID
	other := w.add(named("other", false, []string{w.b}, nil)).ID
	caller := signedIn(w.user(w.a), w.a)
	caller.Role, caller.Rights = credential.RoleManager, []string{sharedRead, sharedWrite}
	require.Equal(t, "write", w.may(caller, theirs))
	require.Empty(t, w.may(caller, other))
}

func TestShared_KeysByScope(t *testing.T) {
	w := newShared(t)
	id := w.add(named("s", false, []string{w.a}, []string{w.a})).ID
	key := func(user string, scopes ...string) credential.Caller {
		return credential.Caller{Kind: credential.Key, Key: ids.New("key"), User: user, Scopes: scopes}
	}
	inside, outside := w.user(w.a), w.user(w.b)
	for name, c := range map[string]struct {
		caller credential.Caller
		want   string
	}{
		"an installation key that reads": {key("", sharedRead), "read"},
		"one that reads and writes":      {key("", sharedRead, sharedWrite), "write"},
		"one that only writes":           {key("", sharedWrite), ""},
		"one without a scope":            {key("", scopeUser), ""},
		"the user's own key":             {key(inside, scopeUser), "write"},
		"the own key of one outside":     {key(outside, scopeUser), ""},
		"acting, with both":              {key(inside, credential.ActForUser, sharedRead, sharedWrite), "write"},
		"acting, only its scope to read": {key(inside, credential.ActForUser, sharedRead), "read"},
		"acting, for one outside":        {key(outside, credential.ActForUser, sharedRead, sharedWrite), ""},
		"acting, without a shared scope": {key(inside, credential.ActForUser, scopeUser), ""},
		"an application of a user inside": {credential.Caller{Kind: credential.User, User: inside, App: true,
			Groups: []string{w.a}, Scopes: []string{scopeUser}}, ""},
	} {
		require.Equal(t, c.want, w.may(c.caller, id), name)
	}
}

func TestShared_Add(t *testing.T) {
	w := newShared(t)
	got := w.add(named("  docs ", false, []string{w.a, w.a}, []string{w.a}))
	require.Equal(t, "docs", got.Name)
	require.Equal(t, []string{w.a}, got.Read)
	require.False(t, got.Making)
	require.Equal(t, int64(1), got.Version)
	require.Equal(t, w.admin.User, got.CreatedBy)
	require.Contains(t, w.mem.objects, "s/"+got.ID+"/space")
	require.Len(t, w.queue.Sent("odin.muninn.space.created"), 1)
	sent := w.queue.Sent("odin.muninn.config.changed")
	require.Len(t, sent, 1)
	require.Equal(t, w.admin.User, sent[0].Actor.ID)
	require.JSONEq(t, `{"kind":"shared_space","id":"`+got.ID+`","by":"`+w.admin.User+`"}`, string(sent[0].Data))

	_, err := w.g.AddShared(t.Context(), w.admin, named("docs", true, nil, nil))
	require.Equal(t, "taken", refused(t, err, "version_conflict")["reason"])

	stranger := ids.New("grp")
	_, err = w.g.AddShared(t.Context(), w.admin, named("x", false, []string{w.a, stranger}, nil))
	d := refused(t, err, "invalid_request")
	require.Equal(t, "read", d["field"])
	require.Equal(t, "unknown_group", d["reason"])
	require.Equal(t, []string{stranger}, d["groups"])
	_, err = w.g.AddShared(t.Context(), w.admin, named("x", true, nil, []string{stranger}))
	require.Equal(t, "write", refused(t, err, "invalid_request")["field"])
	_, err = w.g.AddShared(t.Context(), w.admin, named("x", false, []string{w.a}, []string{w.b}))
	d = refused(t, err, "invalid_request")
	require.Equal(t, "not_in_read", d["reason"])
	require.Equal(t, []string{w.b}, d["groups"])
	for name, bad := range map[string]domain.SharedRequest{
		"no name": named(" ", true, nil, nil), "a long name": named(string(make([]byte, 101)), true, nil, nil),
		"a control character": named("a\nb", true, nil, nil), "not a group": named("x", false, []string{"usr_1"}, nil),
		"nothing said": {},
	} {
		_, err := w.g.AddShared(t.Context(), w.admin, bad)
		require.Error(t, err, name)
		refused(t, err, "invalid_request")
	}
	w.groups.Forget()
	_, err = w.g.AddShared(t.Context(), w.admin, named("x", false, []string{w.a}, nil))
	refused(t, err, "store_unavailable")
	w.add(named("for all", true, nil, nil)) // needs no group
	rows, err := w.g.SharedList(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 2)
}

// The row and the header never end apart.
func TestShared_Add_BrokenBetween(t *testing.T) {
	w := newShared(t)
	w.mem.down = true
	_, err := w.g.AddShared(t.Context(), w.admin, named("s", true, nil, nil))
	require.Error(t, err)
	w.mem.down = false
	rows, err := w.g.SharedList(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Making)
	id := rows[0].ID
	require.Empty(t, w.may(member("owner"), id), "without its header it is not there")
	list, err := w.g.List(t.Context(), member("owner"))
	require.NoError(t, err)
	require.Len(t, list, 1, "the member's own space and no other")

	// At once it may still be under way. That is no conflict: the same request is to be tried again.
	_, err = w.g.AddShared(t.Context(), w.admin, named("s", true, nil, nil))
	refused(t, err, "store_unavailable")
	require.NoError(t, w.g.SweepShared(t.Context()))
	require.True(t, w.table.Held(id).Making, "a sweep leaves what may be under way")

	w.clock.Add(time.Minute)
	got := w.add(named("s", false, []string{w.a}, nil))
	require.Equal(t, id, got.ID, "the next try finishes it")
	require.Equal(t, []string{w.a}, got.Read)
	require.Equal(t, "write", w.may(member("owner"), id))
	require.Empty(t, w.may(signedIn(w.user()), id), "with the lists of the try that finished it")

	w.mem.down = true
	_, err = w.g.AddShared(t.Context(), w.admin, named("t", true, nil, nil))
	require.Error(t, err)
	w.mem.down = false
	w.clock.Add(time.Minute)
	require.NoError(t, w.g.SweepShared(t.Context()))
	rows, err = w.g.SharedList(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 2)
	audit := w.queue.Sent("odin.muninn.config.changed")
	require.Len(t, audit, 2, "one that a try finished, one that the sweep did")
	require.Equal(t, queue.Actor{Kind: "internal", ID: "muninn"}, *audit[1].Actor)
	for _, r := range rows {
		require.False(t, r.Making, r.Name)
		require.Equal(t, "write", w.may(member("owner"), r.ID))
	}
}

// late is a table in which something happens between the look for a name and the row.
type late struct {
	*whotest.Table
	before func()
}

func (l *late) Insert(ctx context.Context, row domain.SharedRow) error {
	if before := l.before; before != nil {
		l.before = nil
		before()
	}
	return l.Table.Insert(ctx, row)
}

// Of two requests with one name at once, the second can finish what the first one broke off, and gets a conflict only for a space
// that is there.
func TestShared_Add_TwoAtOnce(t *testing.T) {
	w := newShared(t)
	table := &late{Table: w.table}
	w.g.Table = table
	table.before = func() {
		w.mem.down = true
		_, err := w.g.AddShared(t.Context(), w.admin, named("s", true, nil, nil))
		require.Error(t, err)
		w.mem.down = false
	}
	_, err := w.g.AddShared(t.Context(), w.admin, named("s", true, nil, nil))
	refused(t, err, "store_unavailable")
	w.clock.Add(time.Minute)
	require.Equal(t, "write", w.may(member("owner"), w.add(named("s", true, nil, nil)).ID))

	table.before = func() { w.add(named("t", true, nil, nil)) }
	_, err = w.g.AddShared(t.Context(), w.admin, named("t", true, nil, nil))
	refused(t, err, "version_conflict")
}

func TestShared_Change(t *testing.T) {
	w := newShared(t)
	row := w.add(named("s", true, nil, nil))
	w.add(named("other", true, nil, nil))
	change := func(r domain.SharedRequest) (domain.SharedRow, error) {
		return w.g.ChangeShared(t.Context(), w.admin, row.ID, r)
	}
	no, read := false, []string{w.a}
	got, err := change(domain.SharedRequest{Version: 1, Everyone: &no, Read: &read})
	require.NoError(t, err)
	require.Equal(t, int64(2), got.Version)
	require.Equal(t, "s", got.Name)
	require.Empty(t, w.may(signedIn(w.user()), row.ID))
	_, err = change(domain.SharedRequest{Version: 1, Read: &read})
	require.Equal(t, int64(2), refused(t, err, "version_conflict")["version"])
	other := "other"
	_, err = change(domain.SharedRequest{Version: 2, Name: &other})
	require.Equal(t, "taken", refused(t, err, "version_conflict")["reason"])
	write := []string{w.b}
	_, err = change(domain.SharedRequest{Version: 2, Write: &write})
	require.Equal(t, "not_in_read", refused(t, err, "invalid_request")["reason"])
	stranger := []string{ids.New("grp")}
	_, err = change(domain.SharedRequest{Version: 2, Read: &stranger})
	require.Equal(t, "unknown_group", refused(t, err, "invalid_request")["reason"])
	_, err = w.g.ChangeShared(t.Context(), w.admin, ids.New("spc"), domain.SharedRequest{Version: 1})
	refused(t, err, "space_not_found")
}

func TestShared_Delete(t *testing.T) {
	w := newShared(t)
	row := w.add(named("s", true, nil, nil))
	header := "s/" + row.ID + "/space"
	callers := []credential.Caller{signedIn(w.user()), member("owner"),
		{Kind: credential.Key, Key: ids.New("key"), Scopes: []string{sharedRead}}}
	for _, c := range callers {
		require.NotEmpty(t, w.may(c, row.ID))
	}
	// The store fails after the row: it is gone for all, and the header goes later.
	w.mem.down = true
	require.Error(t, w.g.RemoveShared(t.Context(), w.admin, row.ID))
	w.mem.down = false
	require.Contains(t, w.mem.objects, header)
	for _, c := range callers {
		require.Empty(t, w.may(c, row.ID))
	}
	require.NoError(t, w.g.SweepShared(t.Context()))
	require.NotContains(t, w.mem.objects, header)
	held := w.table.Held(row.ID)
	require.True(t, held.Deleted && held.HeaderRemoved, "the row stays, so that the id is never used again")
	require.NoError(t, w.g.RemoveShared(t.Context(), w.admin, row.ID), "a repeat does no harm")
	_, err := w.g.SharedOne(t.Context(), row.ID)
	refused(t, err, "space_not_found")
	_, err = w.g.ChangeShared(t.Context(), w.admin, row.ID, domain.SharedRequest{Version: held.Version})
	refused(t, err, "space_not_found")
	refused(t, w.g.RemoveShared(t.Context(), w.admin, ids.New("spc")), "space_not_found")
	require.Len(t, w.queue.Sent("odin.muninn.space.deleted"), 1)
	again := w.add(named("s", true, nil, nil))
	require.NotEqual(t, row.ID, again.ID, "the name is free, the id is not")

	other := w.add(named("t", true, nil, nil))
	require.NoError(t, w.g.RemoveShared(t.Context(), w.admin, other.ID))
	require.NotContains(t, w.mem.objects, "s/"+other.ID+"/space")
}

func deletedGroup(t *testing.T, w *sharedWorld, group string) error {
	t.Helper()
	data, err := json.Marshal(map[string]string{"group": group})
	require.NoError(t, err)
	return w.g.GroupDeleted(t.Context(), queue.Message{Type: "heimdall.group.deleted", Data: data})
}

func TestGroupDeleted_LeavesLists(t *testing.T) {
	w := newShared(t)
	one := w.add(named("one", false, []string{w.a}, []string{w.a}))
	two := w.add(named("two", false, []string{w.a, w.b}, []string{w.a, w.b}))
	all := w.add(named("all", true, nil, []string{w.a}))
	u := w.user(w.a)
	inA := signedIn(u, w.a)
	require.Equal(t, "write", w.may(inA, one.ID))

	// Heimdall takes the group out of the user's record; the token of before still names it. The event is not there.
	w.users.m[u] = credential.Published{}
	require.Empty(t, w.may(inA, one.ID))
	require.Empty(t, w.may(inA, two.ID))
	require.Equal(t, "read", w.may(inA, all.ID))
	// The other way round gives nothing either: both must name it.
	w.users.m[u] = credential.Published{Groups: []string{w.a}}
	require.Empty(t, w.may(signedIn(u), one.ID))

	require.NoError(t, deletedGroup(t, w, w.a))
	require.NoError(t, deletedGroup(t, w, w.a), "twice")
	require.NoError(t, deletedGroup(t, w, ids.New("grp")))
	require.Empty(t, w.table.Held(one.ID).Read)
	require.Empty(t, w.table.Held(one.ID).Write)
	require.False(t, w.table.Held(one.ID).Everyone, "an emptied list is nobody, never all")
	require.Equal(t, []string{w.b}, w.table.Held(two.ID).Read)
	require.Equal(t, []string{w.b}, w.table.Held(two.ID).Write)
	require.True(t, w.table.Held(all.ID).Everyone)
	require.Empty(t, w.table.Held(all.ID).Write)
	require.Equal(t, int64(2), w.table.Held(one.ID).Version)
	require.Empty(t, w.may(signedIn(w.user()), one.ID))
	changed := w.queue.Sent("odin.muninn.config.changed")
	require.Len(t, changed, 3+3, "three made, three changed by the event")
	for _, m := range changed[3:] {
		require.Equal(t, queue.Actor{Kind: "internal", ID: "muninn"}, *m.Actor, "not a member's")
	}

	// A statement that fails gives the event back.
	w.table.SetDown(true)
	require.Error(t, deletedGroup(t, w, w.b))
}

// An event that is lost: the sweep takes the group out, and only when the published list has lacked it twice.
func TestGroupDeleted_LeavesLists_BySweep(t *testing.T) {
	w := newShared(t)
	two := w.add(named("two", false, []string{w.a, w.b}, []string{w.a}))
	sweep := func(after time.Duration) []string {
		w.clock.Add(after)
		require.NoError(t, w.g.SweepShared(t.Context()))
		return w.table.Held(two.ID).Read
	}
	both := w.table.Held(two.ID).Read
	w.groups.Forget() // no record says nothing
	require.Equal(t, both, sweep(0))
	require.Equal(t, both, sweep(time.Hour))
	w.groups.Set(w.b)
	require.Equal(t, both, sweep(0), "seen missing once")
	require.Equal(t, both, sweep(4*time.Minute))
	w.groups.Set(w.a, w.b) // it was a young record
	require.Equal(t, both, sweep(time.Hour))
	w.groups.Set(w.b)
	require.Equal(t, both, sweep(0), "counted anew")
	w.groups.Forget()
	require.Equal(t, both, sweep(time.Hour))
	w.groups.Set(w.b)
	require.Equal(t, both, sweep(0), "a record that was not there also starts the count anew")
	require.Equal(t, []string{w.b}, sweep(missingFor))
	require.Empty(t, w.table.Held(two.ID).Write)
	sent := w.queue.Sent("odin.muninn.config.changed")
	require.Equal(t, queue.Actor{Kind: "internal", ID: "muninn"}, *sent[len(sent)-1].Actor)
	w.groups.Set()
	sweep(0)
	require.Empty(t, sweep(missingFor))
	require.False(t, w.table.Held(two.ID).Everyone)
}

func TestPublishedGroups(t *testing.T) {
	w := newWorld(t)
	c := testkit.Cache(w.clock)
	p := PublishedGroups{c}
	_, known, err := p.Existing(t.Context())
	require.NoError(t, err)
	require.False(t, known)
	for value, want := range map[string]bool{`{"v":1,"groups":["grp_1"]}`: true, `{"v":1,"groups":[]}`: true,
		`{"v":2,"groups":[]}`: false, `nonsense`: false, `{"v":1}`: false} {
		require.NoError(t, c.Set(t.Context(), "heimdall:groups", value, 0))
		got, known, err := p.Existing(t.Context())
		require.NoError(t, err)
		require.Equal(t, want, known, value)
		require.Equal(t, value == `{"v":1,"groups":["grp_1"]}`, got["grp_1"])
	}
	c.SetDown(true)
	_, _, err = p.Existing(t.Context())
	require.Error(t, err)
}

// Without a leader a copy works with what it read, as long as nothing was narrowed since.
func TestShared_NoLeader(t *testing.T) {
	w := newShared(t)
	cached := testkit.Cache(w.clock)
	copyOf := func() *Gate {
		g := w.gate()
		g.Table, g.Groups = w.table, w.groups
		g.Spaces.Cache = cached
		g.Shared = &Kept{From: w.table, Cache: cached, Clock: w.clock}
		return g
	}
	writer, reader := copyOf(), copyOf()
	w.g = writer
	kept := w.add(named("kept", true, nil, nil))
	narrowed := w.add(named("narrowed", true, nil, nil))
	removed := w.add(named("removed", true, nil, nil))
	unseen := w.add(named("unseen", true, nil, nil))
	who := signedIn(w.user())
	may := func(id string) error {
		_, err := reader.Resolve(t.Context(), who, id, true)
		return err
	}
	for _, id := range []string{kept.ID, narrowed.ID, removed.ID} {
		require.NoError(t, may(id))
	}
	// Changed through another copy while there is a leader; this one does not look again.
	no := false
	_, err := writer.ChangeShared(t.Context(), w.admin, narrowed.ID, domain.SharedRequest{Version: 1, Everyone: &no})
	require.NoError(t, err)
	require.NoError(t, writer.RemoveShared(t.Context(), w.admin, removed.ID))

	w.table.SetDown(true)
	require.NoError(t, may(kept.ID))
	for _, id := range []string{narrowed.ID, removed.ID, unseen.ID} {
		require.Error(t, may(id), "a narrower list is not passed over, and what was not read is not guessed")
	}
	list, err := reader.List(t.Context(), who)
	require.NoError(t, err)
	require.Len(t, list, 2, "the user's own space and the one that can be vouched for")
	require.Equal(t, kept.ID, list[1].ID)

	require.NoError(t, cached.Del(t.Context(), "muninn:shared:"+kept.ID))
	require.Error(t, may(kept.ID), "without the cache's word nothing is vouched for")

	w.table.SetDown(false)
	require.NoError(t, may(kept.ID))
	w.table.SetDown(true)
	require.NoError(t, may(kept.ID))
	w.clock.Add(time.Hour)
	require.Error(t, may(kept.ID), "and not for longer than an hour")

	w.table.SetDown(false)
	cached.SetDown(true)
	_, err = writer.ChangeShared(t.Context(), w.admin, kept.ID, domain.SharedRequest{Version: 1, Everyone: &no})
	require.Error(t, err, "a change that no copy could be told of is not made")
	require.True(t, w.table.Held(kept.ID).Everyone)
	require.False(t, errors.Is(err, domain.ErrNameTaken))
}

// A shared space that cannot be finished is tried after one minute, then two, and at last every hour.
func TestSweepShared_WaitsLongerEachTime(t *testing.T) {
	g := &Gate{}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, wait := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		require.True(t, g.due("spc", now))
		g.finished("spc", now, errors.New("no"))
		require.False(t, g.due("spc", now.Add(wait*time.Minute-time.Second)), "%d", wait)
		now = now.Add(wait * time.Minute)
	}
	g.finished("spc", now, nil)
	require.True(t, g.due("spc", now))
}

// No more shared spaces than a listing reads: one more is refused, until one was removed.
func TestShared_NoMoreThanAListingReads(t *testing.T) {
	w := newShared(t)
	first := w.add(named("first", true, nil, nil))
	for i := 1; i < domain.MaxShared; i++ {
		require.NoError(t, w.table.Insert(t.Context(), domain.SharedRow{SharedSpace: domain.SharedSpace{
			ID: ids.New(domain.SpacePrefix), Name: "space" + strconv.Itoa(i), Version: 1}}))
	}
	_, err := w.g.AddShared(t.Context(), w.admin, named("more", true, nil, nil))
	refused(t, err, "invalid_request")
	var e *errs.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, "too_many", e.Details["reason"])
	require.NoError(t, w.g.RemoveShared(t.Context(), w.admin, first.ID))
	w.add(named("more", true, nil, nil))
}
