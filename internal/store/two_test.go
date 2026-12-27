package store

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/stretchr/testify/require"
)

// second is another copy of the service: it shares the cache, the store and the table with the first, and nothing that
// either holds in memory.
func (s sectioned) second() *who.Gate {
	g := s.gate
	return &who.Gate{Spaces: s.freshSpaces(), Creator: g.Creator, Users: g.Users, Shared: g.Shared, Table: g.Table,
		Groups: g.Groups, Consents: g.Consents, Deleted: g.Deleted, Queue: g.Queue, Clock: g.Clock, Tenant: g.Tenant,
		BaseURL: g.BaseURL, Templates: g.Templates, Files: g.Files, Views: g.Views, MembersAccess: g.MembersAccess,
		ConsentHours: g.ConsentHours}
}

// The lock of a catch-up: a copy that lost it stops and leaves it alone, one that works keeps it however long the pass
// takes, and the one of a copy that died ends by itself.
func TestCatchUp_Lock(t *testing.T) {
	const logAt = "/log/"
	lock := func(id string) string { return cache.Key("muninn", "lock", "catchup", id) }
	held := func(s sectioned, id string) string {
		v, _, err := s.gate.Spaces.Cache.Get(context.Background(), lock(id))
		require.NoError(s.t, err)
		return v
	}
	t.Run("taken over", func(t *testing.T) {
		s, id, _ := waitingBehind(t, 3)
		s.mem.onPut = func(key string, r io.Reader) io.Reader {
			if strings.Contains(key, logAt) {
				// The pass took longer than its lock, and another copy has it now.
				require.NoError(t, s.gate.Spaces.Cache.Set(context.Background(), lock(id), "another", time.Hour))
				s.clock.Add(30 * time.Second)
			}
			return r
		}
		logs := len(s.mem.under(logAt))
		require.NoError(t, s.gate.CatchUp(t.Context()))
		s.mem.onPut = nil
		require.Len(t, s.mem.under(logAt), logs+1, "it stops at the next space")
		require.Equal(t, "another", held(s, id), "the other's lock stays")
		require.Equal(t, []string{"past", "active", "waiting"}, s.states(id))
	})
	t.Run("kept while it works", func(t *testing.T) {
		s, id, users := waitingBehind(t, 4)
		other := s.second()
		logs := len(s.mem.under(logAt))
		inside := false
		s.mem.onPut = func(key string, r io.Reader) io.Reader {
			if strings.Contains(key, logAt) && !inside {
				inside = true
				defer func() { inside = false }()
				s.clock.Add(40 * time.Second) // four spaces take longer than the life of the lock
				require.NotEmpty(t, held(s, id))
				require.NoError(t, other.CatchUp(context.Background()), "it finds the lock and does nothing")
			}
			return r
		}
		require.NoError(t, s.gate.CatchUp(t.Context()))
		require.Len(t, s.mem.under(logAt), logs+len(users))
		require.Equal(t, []string{"past", "past", "active"}, s.states(id))
		require.Empty(t, held(s, id))
	})
	t.Run("a copy that died", func(t *testing.T) {
		s, id, _ := waitingBehind(t, 2)
		require.NoError(t, s.gate.Spaces.Cache.Set(t.Context(), lock(id), "the dead one", time.Minute))
		require.NoError(t, s.second().CatchUp(t.Context()))
		require.Equal(t, []string{"past", "active", "waiting"}, s.states(id))
		s.clock.Add(61 * time.Second)
		require.NoError(t, s.second().CatchUp(t.Context()))
		require.Equal(t, []string{"past", "past", "active"}, s.states(id))
	})
}

// What is asked for while a pass runs is not ended by that pass.
func TestCatchUp_AskedWhileRunning_Stays(t *testing.T) {
	s, id, _ := waitingBehind(t, 2)
	asked := func() bool {
		_, found, err := s.gate.Spaces.Cache.Get(context.Background(), cache.Key("muninn", "catchup", id))
		require.NoError(t, err)
		return found
	}
	did := false
	s.mem.onPut = func(key string, r io.Reader) io.Reader {
		if strings.Contains(key, "/log/") && !did {
			did = true
			require.Equal(t, 204, s.do(s.admin, "POST", templates+"/"+id+"/catch-up", nil).status)
		}
		return r
	}
	require.NoError(t, s.gate.CatchUp(t.Context()))
	s.mem.onPut = nil
	require.True(t, asked())
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.False(t, asked())
}

// deaf loses the alerts while it is told to.
type deaf struct {
	queue.Publisher
	lose  bool
	heard []string
}

func (q *deaf) Publish(ctx context.Context, subject string, actor queue.Actor, data any) error {
	if strings.Contains(subject, ".alert.") {
		if q.lose {
			return errors.New("away")
		}
		key, _ := data.(map[string]any)["key"].(string)
		q.heard = append(q.heard, subject[strings.LastIndex(subject, ".")+1:]+" "+key)
	}
	return q.Publisher.Publish(ctx, subject, actor, data)
}

// An alert that did not leave is sent with the next failure; it ends when no space is marked any more.
func TestFailed_AlertSentAgainAndEnded(t *testing.T) {
	s, id, user, _ := behind(t)
	q := &deaf{Publisher: s.gate.Queue, lose: true}
	s.gate.Queue = q
	require.Equal(t, "active", s.draft(id, addBig, 0))
	free := full(s)
	require.Equal(t, 1, s.open(user))
	require.Empty(t, q.heard)
	q.lose = false
	s.clock.Add(11 * time.Minute)
	require.Equal(t, 1, s.open(user))
	key := "muninn.template.not_brought_up." + id
	require.Equal(t, []string{"raised " + key}, q.heard)
	free()
	_, s.admin = s.member("admin")
	require.Equal(t, "active", s.draft(id, addCity, 2))
	require.NoError(t, s.gate.CatchUp(t.Context()))
	require.Equal(t, []string{"raised " + key, "cleared " + key}, q.heard)
	require.NotContains(t, s.header(user), `"reason"`)
}

// After a fault of the store the space is left alone for a minute, not tried at every request.
func TestOpen_PassingFault_ShortWait(t *testing.T) {
	s, id, user, _ := behind(t)
	require.Equal(t, "active", s.draft(id, addPhone, 0))
	writes := 0
	s.mem.onPut = func(key string, r io.Reader) io.Reader {
		if strings.Contains(key, user) {
			writes++
			return iotest.ErrReader(errs.New("store_unavailable"))
		}
		return r
	}
	require.Equal(t, 1, s.open(user))
	tried := writes
	require.Positive(t, tried)
	require.Equal(t, 1, s.open(user))
	require.Equal(t, tried, writes, "nothing is tried again at once")
	s.mem.onPut = nil
	s.clock.Add(61 * time.Second)
	require.Equal(t, 2, s.open(user))
}

// The release before writes the bytes of a space alone: the user is listed, with the files unknown.
func TestAdminSpaces_EntryOfTheReleaseBefore(t *testing.T) {
	w := newWorld(t)
	w.file("a.md", 0, "one")
	require.NoError(t, w.gate.Spaces.Cache.Set(t.Context(), space.SizeKey(w.user), "12", 0))
	_, admin := w.member("admin")
	got := w.do(admin, "GET", "/muninn/v1/admin/spaces?sort=files", nil)
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Equal(t, []any{map[string]any{"user": w.user, "files": nil, "bytes": 12.0, "changed_at": nil}}, got.json(t)["spaces"])
}

// Another copy marks a space while the catch-up mends its header: the mark stays.
func TestCatchUp_MarkWrittenMeanwhile_Kept(t *testing.T) {
	s, id, users := waitingBehind(t, 1)
	user, err := space.NewID(s.gate.Tenant, users[0])
	require.NoError(t, err)
	s.patch(users[0], &space.Template{ID: id, Version: 0})
	s.gate.Spaces = s.freshSpaces()
	marked := false
	s.mem.onGet = func(key string, r io.Reader) io.Reader {
		if !strings.Contains(key, "/log/") || marked {
			return r
		}
		// At the first read, which is past the store's own lock.
		return &before{r: r, do: func() {
			marked = true
			require.NoError(t, s.gate.Creator.WriteHint(context.Background(), user, &space.Template{ID: id, Version: 0},
				[]byte(`{"version":9,"reason":"sql_error"}`)))
		}}
	}
	require.NoError(t, s.gate.CatchUp(t.Context()))
	s.mem.onGet = nil
	require.True(t, marked)
	require.Contains(t, s.header(users[0]), `"version":9`)
}

// While a space stays behind, the next pass waits longer each time; "try again" ends the wait.
func TestCatchUp_WaitsLongerWhileBehind(t *testing.T) {
	s, id, _ := waitingBehind(t, 1)
	tries := 0
	s.mem.onPut = func(key string, r io.Reader) io.Reader {
		if strings.Contains(key, "/log/") {
			tries++
			return iotest.ErrReader(errs.New("store_unavailable"))
		}
		return r
	}
	pass := func(after time.Duration) int {
		s.clock.Add(after)
		before := tries
		require.NoError(t, s.gate.CatchUp(t.Context()))
		return tries - before
	}
	require.Positive(t, pass(0))
	require.Zero(t, pass(4*time.Second))
	s.clock.Add(61 * time.Second) // past the short wait of the space itself
	require.Positive(t, pass(0))
	require.Zero(t, pass(9*time.Second), "the second wait is twice the first")
	s.mem.onPut = nil
	require.Equal(t, 204, s.do(s.admin, "POST", templates+"/"+id+"/catch-up", nil).status)
	s.clock.Add(61 * time.Second)
	pass(0)
	require.Equal(t, []string{"past", "past", "active"}, s.states(id))
}

// before runs do once, ahead of the first read.
type before struct {
	r  io.Reader
	do func()
}

func (b *before) Read(p []byte) (int, error) {
	if do := b.do; do != nil {
		b.do = nil
		do()
	}
	return b.r.Read(p)
}
