package who

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/stretchr/testify/require"
)

func deletedMessage(t *testing.T, data any) queue.Message {
	t.Helper()
	b, err := json.Marshal(data)
	require.NoError(t, err)
	return queue.Message{Type: "heimdall.user.deleted", Data: b}
}

func (w *world) headed(t *testing.T, owner string) bool {
	t.Helper()
	id, err := space.NewID(w.tenant, owner)
	require.NoError(t, err)
	there, err := w.gate().Spaces.Headed(t.Context(), id)
	require.NoError(t, err)
	return there
}

// A deleted user's space cannot be opened from then on, what others may do in it is forgotten, and the index service
// is told to remove the rest. Told twice, late or in another order, it is the same; nobody else loses anything.
func TestUserDeleted(t *testing.T) {
	w := newWorld(t)
	u, other := w.user(), w.user()
	g := w.gate()
	for _, user := range []string{u, other} {
		w.filled(user, "text")
		_, err := w.consents.Ask(t.Context(), domain.AccessRequest{ID: "r" + user, User: user, Member: "usr_m", State: domain.Asked})
		require.NoError(t, err)
		for _, k := range []string{"head", "size"} {
			require.NoError(t, g.Spaces.Cache.Set(t.Context(), cache.Key("muninn", k, user), "1", 0))
		}
	}
	gone := deletedMessage(t, map[string]any{"user": u})

	// The record is still published: whether the user is deleted is not known yet, so the row waits.
	require.NoError(t, g.UserDeleted(t.Context(), gone))
	require.True(t, w.headed(t, u))
	require.False(t, w.deleted.rows[u].done)
	// Nor is it when the record cannot be read.
	delete(w.users.m, u)
	w.users.err = errs.New("cache_unavailable")
	require.NoError(t, g.UserDeleted(t.Context(), gone))
	w.users.err = nil
	require.True(t, w.headed(t, u))
	require.False(t, w.deleted.rows[u].done)
	require.Empty(t, w.queue.Sent(sharedDeleted))

	for n := range 3 {
		require.NoError(t, g.UserDeleted(t.Context(), gone))
		require.False(t, w.headed(t, u))
		require.True(t, w.headed(t, other))
		sent := w.queue.Sent(sharedDeleted)
		require.Len(t, sent, n+1)
		require.JSONEq(t, `{"space":"`+u+`"}`, string(sent[n].Data))
	}
	for user, want := range map[string]bool{u: false, other: true} {
		rows, err := w.consents.List(t.Context(), user, 10)
		require.NoError(t, err)
		require.Equal(t, want, len(rows) == 1)
		for _, k := range []string{"head", "size"} {
			_, ok, err := g.Spaces.Cache.Get(t.Context(), cache.Key("muninn", k, user))
			require.NoError(t, err)
			require.Equal(t, want, ok, k)
		}
	}
	// The same person signed up again: another id, another space.
	again := w.user()
	w.filled(again, "new")
	require.NoError(t, g.UserDeleted(t.Context(), gone))
	require.True(t, w.headed(t, again))
}

// What does not name a user is told and not tried again; a shared space is not removed by it.
func TestUserDeleted_WhatItDoesNotName(t *testing.T) {
	w := newWorld(t)
	for _, data := range []any{map[string]any{}, map[string]any{"user": ""}, "x", map[string]any{"user": "spc_1"},
		map[string]any{"user": 1}, map[string]any{"user": "usr_../x"}} {
		require.NoError(t, w.gate().UserDeleted(t.Context(), deletedMessage(t, data)))
	}
	require.Empty(t, w.mem.asked)
	require.Empty(t, w.queue.Sent(sharedDeleted))
}

// The message is taken only once the user is written down: before that nothing else is done, and it comes again.
func TestUserDeleted_IsWrittenDownFirst(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "text")
	delete(w.users.m, u)
	gone := deletedMessage(t, map[string]any{"user": u})
	w.deleted.err = errs.New("store_unavailable")
	require.Error(t, w.gate().UserDeleted(t.Context(), gone))
	require.True(t, w.headed(t, u))
	w.deleted.err = nil
	w.mem.onPut = nil
	require.NoError(t, w.gate().UserDeleted(t.Context(), gone))
	require.Equal(t, []string{"add " + u, "done " + u}, w.deleted.order)
	require.False(t, w.headed(t, u))
}

// The message does not come again. For two days the store is away: any copy goes on until it is done, less and less
// often, the figures say how many wait and how long, and the admin is told after a day.
func TestSweepDeleted_UntilItIsDone(t *testing.T) {
	w := newWorld(t)
	u, second := w.user(), w.user()
	for _, user := range []string{u, second} {
		w.filled(user, "text")
		delete(w.users.m, user)
	}
	w.mem.down = true
	one, two := w.gate(), w.gate()
	// The copies share the cache, where it stands what the admin was told.
	two.Spaces.Cache = one.Spaces.Cache
	require.NoError(t, one.UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": u})))
	w.clock.Add(time.Hour)
	require.NoError(t, one.UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": second})))
	tries := func() (n int) {
		for _, o := range w.deleted.order {
			if strings.HasPrefix(o, "later") {
				n++
			}
		}
		return n
	}
	for range 2 * 60 * 22 {
		w.clock.Add(30 * time.Second)
		require.NoError(t, two.SweepDeleted(t.Context()))
	}
	require.Empty(t, w.queue.Sent(alertRaised))
	n, age := two.Deleting()
	require.EqualValues(t, 2, n)
	require.Equal(t, 23*time.Hour, age.Round(time.Hour))
	require.Less(t, tries(), 2*(8+22))
	require.Greater(t, tries(), 2*22)
	for range 2 * 60 * 25 {
		w.clock.Add(30 * time.Second)
		require.NoError(t, one.SweepDeleted(t.Context()))
		require.NoError(t, two.SweepDeleted(t.Context()))
	}
	alerts := w.queue.Sent(alertRaised)
	require.Len(t, alerts, 2, "once a day")
	require.JSONEq(t, `{"key":"muninn.users.not_removed","severity":"critical","data":{"waiting":2,"hours":24}}`, string(alerts[0].Data))
	require.True(t, w.headed0(u))

	w.mem.down = false
	w.clock.Add(time.Hour)
	require.NoError(t, two.SweepDeleted(t.Context()))
	for _, user := range []string{u, second} {
		require.False(t, w.headed(t, user))
	}
	n, age = two.Deleting()
	require.Zero(t, n)
	require.Zero(t, age)
	require.Len(t, w.queue.Sent(alertCleared), 1)
	asked := len(w.deleted.order)
	w.clock.Add(24 * time.Hour)
	require.NoError(t, one.SweepDeleted(t.Context()))
	require.Len(t, w.deleted.order, asked, "it is done")
}

// headed0 looks without asking the store.
func (w *world) headed0(owner string) bool {
	return len(w.mem.under(owner+"/"+space.HeaderName)) == 1
}

// Whatever fails, the next sweep ends the work.
func TestUserDeleted_AFaultAtEveryStep(t *testing.T) {
	for name, fail := range map[string]func(w *world, on bool){
		"the store": func(w *world, on bool) { w.mem.down = on },
		"the table": func(w *world, on bool) {
			w.consents.err = map[bool]error{true: errs.New("store_unavailable")}[on]
		},
		"the queue": func(w *world, on bool) { w.queue.SetDown(on) },
	} {
		w := newWorld(t)
		u := w.user()
		w.filled(u, "text")
		delete(w.users.m, u)
		gone := deletedMessage(t, map[string]any{"user": u})
		fail(w, true)
		require.NoError(t, w.gate().UserDeleted(t.Context(), gone), name)
		require.False(t, w.deleted.rows[u].done, name)
		fail(w, false)
		require.NoError(t, w.gate().SweepDeleted(t.Context()), name)
		require.False(t, w.deleted.rows[u].done, "%s: not before its time", name)
		w.clock.Add(deletedAgain)
		require.NoError(t, w.gate().SweepDeleted(t.Context()), name)
		require.True(t, w.deleted.rows[u].done, name)
		require.False(t, w.headed(t, u), name)
		require.NotEmpty(t, w.queue.Sent(sharedDeleted), name)
	}
}

// A user who is deleted while the space is made has none afterwards.
func TestUserDeleted_WhileTheSpaceIsMade(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	g := w.gate()
	w.mem.onPut = func(key string) {
		w.mem.onPut = nil
		w.users.mu.Lock()
		delete(w.users.m, u)
		w.users.mu.Unlock()
		require.NoError(t, w.gate().UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": u})))
	}
	_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	require.Error(t, err)
	require.False(t, w.headed(t, u))
	require.Len(t, w.queue.Sent(sharedDeleted), 2, "once by the message, once by the making")
}
