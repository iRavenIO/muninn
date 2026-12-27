package who

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/index"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

var tableAway = errs.New("store_unavailable", map[string]any{"store": "database"})

// steps is the object store as one copy sees it: before runs before each request of this copy, after when it is done.
type steps struct {
	*memory
	before func(op, key string) error
	after  func(op, key string)
}

func (s *steps) do(op, key string, f func() error) error {
	if s.before != nil {
		if err := s.before(op, key); err != nil {
			return err
		}
	}
	err := f()
	if s.after != nil {
		s.after(op, key)
	}
	return err
}

func (s *steps) Get(ctx context.Context, key string) (out io.ReadCloser, err error) {
	err = s.do("get", key, func() (err error) { out, err = s.memory.Get(ctx, key); return })
	return
}

func (s *steps) PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) (did bool, err error) {
	err = s.do("create", key, func() (err error) { did, err = s.memory.PutIfAbsent(ctx, key, r, size); return })
	return
}

func (s *steps) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	return s.do("put", key, func() error { return s.memory.Put(ctx, key, r, size) })
}

func (s *steps) Delete(ctx context.Context, key string) error {
	return s.do("delete", key, func() error { return s.memory.Delete(ctx, key) })
}

func (w *world) seenBy(g *Gate, s *steps) {
	s.memory = w.mem
	g.Spaces.Objects, g.Creator.Objects = s, s
}

// scripts is the fake cache with the one script that a lease runs.
type scripts struct{ *testkit.FakeCache }

func (s scripts) Run(ctx context.Context, _ *cache.Script, keys []string, args ...any) (any, error) {
	v, ok, err := s.Get(ctx, keys[0])
	if err != nil || !ok || len(args) != 1 || v != args[0] {
		return int64(0), err
	}
	return int64(1), s.Del(ctx, keys[0])
}

// lateDays lets some days pass, with the walk of the service `index`, its looks, and the sweeps of the service `store`.
func (w *world) lateDays() {
	w.t.Helper()
	now := func(context.Context) (time.Time, error) { return w.clock.Now(), nil }
	c := scripts{testkit.Cache(w.clock)}
	g := w.gate()
	s := g.Spaces
	worker := &index.Worker{Spaces: &space.Spaces{Objects: w.mem, Cache: c, Queue: w.queue, Clock: w.clock, Conditional: s.Conditional,
		Keys:   seal.NewKeys(w.keys, w.clock, func() time.Duration { return time.Hour }),
		Limits: s.Limits, CacheBytes: s.CacheBytes, Hold: s.Hold}, Tenant: w.tenant, Cache: c, Clock: w.clock, Other: now, StoreTime: now,
		Dead:  w.deleted.Known,
		Again: func(ctx context.Context, owner string) error { return w.deleted.Again(ctx, owner, w.clock.Now()) },
		Ready: func() bool { return true }, Policy: func() space.Policy {
			return space.Policy{KeepFor: 1000 * time.Hour, KeepCount: 20, TrashFor: 1000 * time.Hour}
		},
		Bounds: func() vec.Bounds { return vec.Bounds{Rows: 100, Bytes: 1 << 20} }, Memory: func() int64 { return 1 << 30 }}
	seen := 0
	for range 4 {
		w.clock.Add(25 * time.Hour)
		require.NoError(w.t, worker.Walk(w.t.Context()))
		require.NoError(w.t, g.SweepDeleted(w.t.Context()))
		sent := w.queue.Sent(sharedDeleted)
		for _, m := range sent[seen:] {
			require.NoError(w.t, worker.Deleted(w.t.Context(), m.Message))
		}
		seen = len(sent)
		require.NoError(w.t, worker.Look(w.t.Context()))
	}
}

// deletes is Heimdall's deletion of a user, heard by another copy.
func (w *world) deletes(user string) {
	w.t.Helper()
	w.users.mu.Lock()
	delete(w.users.m, user)
	w.users.mu.Unlock()
	require.NoError(w.t, w.gate().UserDeleted(w.t.Context(), deletedMessage(w.t, map[string]any{"user": user})))
}

// One copy makes the space, and before it has looked at what it made another serves the same user, whose upload is under
// way. For a moment the user's record is missing (an emptied cache, a suspension, a deletion that Heimdall refuses) or
// cannot be read. That proves nothing: nothing is removed, the upload is kept, and the user goes on.
func TestMaking_AMissingRecordProvesNothing(t *testing.T) {
	for name, trouble := range map[string]func(w *world, u string){
		"missing": func(w *world, u string) { w.users.mu.Lock(); delete(w.users.m, u); w.users.mu.Unlock() },
		"not to be had": func(w *world, _ string) {
			w.users.mu.Lock()
			w.users.err = errs.New("cache_unavailable")
			w.users.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			u := w.user()
			first := w.gate()
			var writer *Writer
			w.seenBy(first, &steps{after: func(op, key string) {
				if op != "create" || writer != nil {
					return
				}
				a, err := w.gate().Resolve(t.Context(), signedIn(u), "me", true)
				require.NoError(t, err)
				writer, err = a.Write()
				require.NoError(t, err)
				trouble(w, u)
			}, before: func(op, key string) error {
				if op == "delete" {
					t.Errorf("%s was to be removed", key)
				}
				return nil
			}})
			_, err := first.Resolve(t.Context(), signedIn(u), "me", true)
			require.Error(t, err, "it fails, and leaves what is there")
			require.True(t, w.headed(t, u))
			require.Empty(t, w.queue.Sent(sharedDeleted))
			_, _, err = writer.Commit(t.Context(), []space.Change{put("notes/mine.md", "text")})
			require.NoError(t, err)
			w.lateDays()

			w.users.err, w.users.m[u] = nil, credential.Published{}
			for _, g := range []*Gate{first, w.gate()} {
				a, err := g.Resolve(t.Context(), signedIn(u), "me", true)
				require.NoError(t, err)
				n, err := a.Numbers(t.Context())
				require.NoError(t, err)
				require.EqualValues(t, 1, n.Files)
			}
		})
	}
}

// The user is deleted before any request of a making to the object store, and from then on the making goes on, or stops
// at any later request, or cannot read the user's record or the table. Whatever it leaves, the old token gets nothing
// and writes nothing, and some days later no object of the user is there.
func TestMaking_TheUserIsDeletedAtEveryStep(t *testing.T) {
	for _, from := range []string{"no template", "a template"} {
		for _, then := range []string{"goes on", "the record cannot be read", "the table is away", "stops"} {
			t.Run(from+", "+then, func(t *testing.T) {
				tried := 0
				for at, ended := 1, false; !ended; at++ {
					require.Less(t, at, 60)
					stops := 1
					if then == "stops" {
						stops = 12
					}
					for more := range stops {
						w := newWorld(t)
						if from == "a template" {
							w.template("first", domain.ForUser, true)
						}
						u, neighbour := w.user(), w.user()
						w.filled(neighbour, "text")
						// Its old log may go in the days that follow, its key and its files not.
						others := append(w.mem.under("u/"+neighbour+"/v/"), "u/"+neighbour+"/space")
						require.Greater(t, len(others), 1)
						g := w.gate()
						life, stop := context.WithCancel(t.Context())
						defer stop()
						g.Life = life
						n := 0
						w.seenBy(g, &steps{before: func(string, string) error {
							if n++; n == at {
								w.deletes(u)
								switch then {
								case "the record cannot be read":
									w.users.err = errs.New("cache_unavailable")
								case "the table is away":
									w.deleted.err = tableAway
								}
							}
							if then == "stops" && n >= at+more {
								stop()
								return errs.New("store_unavailable", map[string]any{"store": "object"})
							}
							return nil
						}})
						a, err := g.Resolve(t.Context(), signedIn(u), "me", true)
						if ended = n < at; ended {
							require.NoError(t, err)
							break
						}
						tried++
						why := fmt.Sprintf("deleted at %d, stopped after %d more", at, more)
						w.users.err, w.deleted.err = nil, nil
						var late *Writer
						if err == nil {
							late, err = a.Write()
							require.NoError(t, err)
						}

						before := w.mem.under(u)
						w.clock.Add(5 * time.Second) // what a copy may remember
						for _, again := range []*Gate{w.gate(), g} {
							_, err = again.Resolve(t.Context(), signedIn(u), "me", true)
							require.Equal(t, "space_not_found", code(err), why)
						}
						require.ElementsMatch(t, before, w.mem.under(u), why)
						if late != nil {
							// A request that began before the row: what it still writes goes too.
							_, _, _ = late.Commit(t.Context(), []space.Change{put("late.md", "text")})
						}
						w.lateDays()
						require.Empty(t, w.mem.under(u), why)
						require.Subset(t, w.mem.under("u/"+neighbour+"/"), others)
						require.True(t, w.deleted.rows[u].done, why)
					}
				}
				require.Greater(t, tried, 4)
			})
		}
	}
}

// The making finds the row, which is done, and the header that it wrote cannot be removed at that moment: the row waits
// again, and the next sweep does it without waiting for the walk.
func TestMaking_TheRowIsWorkedAgain(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	g := w.gate()
	deleted := false
	w.seenBy(g, &steps{before: func(op, _ string) error {
		if op == "create" && !deleted {
			deleted = true
			w.deletes(u)
			require.True(t, w.deleted.rows[u].done)
		}
		if op == "delete" {
			return errs.New("store_unavailable", map[string]any{"store": "object"})
		}
		return nil
	}})
	_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	require.Equal(t, "space_not_found", code(err))
	require.True(t, w.headed(t, u))
	require.False(t, w.deleted.rows[u].done)
	w.clock.Add(deletedAgain)
	require.NoError(t, w.gate().SweepDeleted(t.Context()))
	require.False(t, w.headed(t, u))
	require.True(t, w.deleted.rows[u].done)
}

// A writer that was given out before the user was deleted commits after the row is there and all is removed: the walk
// finds it, though the row was done.
func TestUserDeleted_ACommitAfterAll(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "text")
	a, err := w.gate().Resolve(t.Context(), signedIn(u), "me", true)
	require.NoError(t, err)
	late, err := a.Write()
	require.NoError(t, err)
	header := w.mem.objects["u/"+u+"/space"]
	w.deletes(u)
	w.lateDays()
	require.Empty(t, w.mem.under(u))
	_, _, _ = late.Commit(t.Context(), []space.Change{put("late.md", "text")})
	w.lateDays()
	require.Empty(t, w.mem.under(u))

	// A header that comes back, as from a backup.
	w.mem.objects["u/"+u+"/space"] = header
	_, err = w.gate().Resolve(t.Context(), signedIn(u), "me", true)
	require.Equal(t, "space_not_found", code(err))
	w.lateDays()
	require.Empty(t, w.mem.under(u))
}

// Whoever asks for the header of a space to be removed, it goes only when the table says that the owner is gone.
func TestHeader_GoesOnlyWithTheProof(t *testing.T) {
	w := newShared(t)
	u := w.user()
	w.filled(u, "text")
	delete(w.users.m, u)
	row := w.add(named("s", true, nil, nil))
	for name, remove := range map[string]func() error{
		"a user": func() error { return w.g.forgetUser(t.Context(), u) },
		"shared": func() error { return w.g.dropHeader(t.Context(), row.ID) },
	} {
		require.Error(t, remove(), name)
		w.deleted.err = tableAway
		w.table.SetDown(true)
		require.Error(t, remove(), name)
		w.deleted.err = nil
		w.table.SetDown(false)
	}
	require.Contains(t, w.mem.objects, "u/"+u+"/space")
	require.Contains(t, w.mem.objects, "s/"+row.ID+"/space")
	require.Empty(t, w.queue.Sent(sharedDeleted))
	require.NoError(t, w.g.UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": u})))
	require.NoError(t, w.g.RemoveShared(t.Context(), w.admin, row.ID))
	require.NotContains(t, w.mem.objects, "u/"+u+"/space")
	require.NotContains(t, w.mem.objects, "s/"+row.ID+"/space")
}

// A user who has a row is refused, whatever the token and whichever space, before anything is asked of the object store;
// so is who looks into the user's space. That the record is still published changes nothing.
func TestResolve_ADeletedUser(t *testing.T) {
	w := newShared(t)
	u := w.user()
	w.filled(u, "text")
	row := w.add(named("s", true, nil, nil))
	require.NoError(t, w.deleted.Add(t.Context(), u, w.clock.Now()))
	w.g = w.gate()
	w.g.Table, w.g.Shared, w.g.Groups = w.table, w.table, w.groups
	asked := len(w.mem.asked)
	for name, c := range map[string]credential.Caller{"signed in": signedIn(u), "an application": app(u, scopeUser), "a key": ownKey(u, scopeUser),
		"a key for users": actingKey(u, scopeUser, sharedRead, sharedWrite)} {
		for _, ref := range []string{"me", u, row.ID} {
			_, err := w.g.Resolve(t.Context(), c, ref, true)
			require.Equal(t, "space_not_found", code(err), "%s: %s", name, ref)
		}
	}
	for _, content := range []bool{true, false} {
		_, err := w.g.Resolve(t.Context(), member("owner"), u, content)
		require.Equal(t, "space_not_found", code(err))
	}
	require.Len(t, w.mem.asked, asked)
	_, err := w.g.Resolve(t.Context(), signedIn(w.user()), row.ID, true)
	require.NoError(t, err, "others go on")
}

// That a user is there is remembered for five seconds in each copy, and that one was deleted is not: it is asked again.
func TestResolve_HowLongALivingUserIsRemembered(t *testing.T) {
	w := newWorld(t)
	u := w.user()
	w.filled(u, "text")
	g := w.gate()
	look := func() string { _, err := g.Resolve(t.Context(), signedIn(u), "me", true); return code(err) }
	was := w.deleted.asked
	for range 50 {
		require.Empty(t, look())
		w.clock.Add(99 * time.Millisecond)
	}
	require.Equal(t, 1, w.deleted.asked-was)
	require.NoError(t, w.deleted.Add(t.Context(), u, w.clock.Now()))
	w.clock.Add(50 * time.Millisecond)
	require.Equal(t, "space_not_found", look(), "five seconds and no more")
	require.Equal(t, "space_not_found", look())
	// Whoever hears of the deletion remembers nothing of the kind.
	v := w.user()
	w.filled(v, "text")
	_, err := g.Resolve(t.Context(), signedIn(v), "me", true)
	require.NoError(t, err)
	require.NoError(t, g.UserDeleted(t.Context(), deletedMessage(t, map[string]any{"user": v})))
	_, err = g.Resolve(t.Context(), signedIn(v), "me", true)
	require.Equal(t, "space_not_found", code(err))
}

// The table does not answer: a space that is there is used as long as Heimdall publishes its user, and refused when that
// is not to be seen either; no space is made.
func TestResolve_TheTableOfTheDeletedIsAway(t *testing.T) {
	w := newWorld(t)
	u, fresh := w.user(), w.user()
	w.filled(u, "text")
	w.deleted.err = tableAway
	look := func(user string) string {
		_, err := w.gate().Resolve(t.Context(), signedIn(user), "me", true)
		return code(err)
	}
	require.Empty(t, look(u))
	require.Equal(t, "store_unavailable", look(fresh))
	require.Empty(t, w.mem.under(fresh))
	w.users.err = errs.New("cache_unavailable")
	require.Equal(t, "store_unavailable", look(u))
	w.users.err = nil
	delete(w.users.m, u)
	require.Equal(t, "store_unavailable", look(u))
	require.True(t, w.headed(t, u))
}

// Nothing is written of a deleted user's consents either, neither by the user nor by who asks.
func TestConsents_OfADeletedUser(t *testing.T) {
	w := newWorld(t)
	w.mode = domain.AccessConsent
	u, g, asks := w.user(), w.gate(), member("owner")
	w.users.m[asks.User] = credential.Published{}
	r, err := g.Ask(t.Context(), asks, u, "why")
	require.NoError(t, err)
	require.NoError(t, w.deleted.Add(t.Context(), u, w.clock.Now()))
	before := fmt.Sprint(w.consents.rows)
	_, err = g.Answer(t.Context(), signedIn(u), r.ID, true, 24)
	require.Equal(t, "space_not_found", code(err))
	require.Equal(t, "space_not_found", code(g.End(t.Context(), signedIn(u), r.ID)))
	_, err = g.Ask(t.Context(), member("owner"), u, "why")
	require.Equal(t, "space_not_found", code(err))
	require.NoError(t, w.deleted.Add(t.Context(), asks.User, w.clock.Now()))
	_, err = g.Ask(t.Context(), asks, w.user(), "why")
	require.Equal(t, "space_not_found", code(err))
	require.Equal(t, before, fmt.Sprint(w.consents.rows))
	w.deleted.err = tableAway
	_, err = g.Ask(t.Context(), member("owner"), w.user(), "why")
	require.Equal(t, "store_unavailable", code(err))
	require.True(t, ids.Valid(r.ID, domain.GrantPrefix))
}
