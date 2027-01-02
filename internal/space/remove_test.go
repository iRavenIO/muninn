package space

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// A deleted space goes whole, in as many looks as it takes, and nothing of any other: also not of one whose id begins
// with its id.
func TestRemoveSpace(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	for n := range 5 {
		must(t, sp, create(fmt.Sprint(n), "x"))
	}
	w.snapshot(t)
	require.NoError(t, sp.PutRecord(t.Context(), w.clock.Now(), ids.New(domain.RecordPrefix), []byte("{}")))
	w.mem.set(w.key(areaDir+"folder/object."), []byte("of the area"))
	longer := strings.TrimSuffix(w.key(""), "/") + "x/v/file"
	shared := "s/" + ids.New(domain.SpacePrefix) + "/space"
	for _, k := range []string{longer, shared} {
		w.mem.set(k, []byte("another's"))
	}
	s := w.copyOf()

	removed, done, err := s.RemoveSpace(t.Context(), w.id, 100)
	require.ErrorIs(t, err, ErrSpaceThere)
	require.False(t, done)
	require.Zero(t, removed)
	require.Len(t, w.mem.under(w.key("")), 5+5+1+1+1+1)

	require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
	total, looks := 0, 0
	for done = false; !done; looks++ {
		require.Less(t, looks, 10)
		removed, done, err = s.RemoveSpace(t.Context(), w.id, 5)
		require.NoError(t, err)
		require.LessOrEqual(t, removed, 5)
		total += removed
	}
	require.Equal(t, 12, total)
	require.ElementsMatch(t, []string{longer, shared}, w.mem.under(""))
	for _, k := range []string{"head", "size"} {
		_, ok, err := w.cache.Get(t.Context(), cache.Key("muninn", k, w.id.Owner()))
		require.NoError(t, err)
		require.False(t, ok, k)
	}
	removed, done, err = s.RemoveSpace(t.Context(), w.id, 5)
	require.NoError(t, err)
	require.True(t, done, "again is no fault")
	require.Zero(t, removed)
}

// A header that is there in any way, and a store that does not say, both end the removal; so does a header that comes
// back between two pages.
func TestRemoveSpace_NeverALivingOne(t *testing.T) {
	for name, meet := range map[string]func(op, key string) fault{
		"no answer to the reading": func(op, _ string) fault { return map[bool]fault{true: broken}[op == "get"] },
		"no answer to the listing": func(op, _ string) fault { return map[bool]fault{true: broken}[op == "list"] },
	} {
		w := newWorld(t, true)
		must(t, w.space(), create("a", "1"))
		require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
		before := w.mem.under("")
		w.mem.meet = meet
		_, done, err := w.copyOf().RemoveSpace(t.Context(), w.id, 100)
		require.Error(t, err, name)
		require.False(t, done)
		require.Equal(t, before, w.mem.under(""), name)
	}

	w := newWorld(t, true)
	header := w.mem.objects[w.key(HeaderName)]
	for n := range listPage + 5 {
		w.mem.set(w.key(fmt.Sprintf("v/%06d", n)), nil)
	}
	require.NoError(t, w.mem.Delete(t.Context(), w.key(HeaderName)))
	deletes := 0
	w.mem.after = func(op, _ string) {
		if op == "delete" {
			if deletes++; deletes == 10 {
				w.mem.set(w.key(HeaderName), header)
			}
		}
	}
	_, done, err := w.copyOf().RemoveSpace(t.Context(), w.id, 1<<20)
	require.ErrorIs(t, err, ErrSpaceThere)
	require.False(t, done)
	require.Contains(t, w.mem.under(""), w.key(HeaderName), "the header itself is never removed here")
	require.Len(t, w.mem.under(w.key("v/")), listPage+5-lookAgain, "at most what goes between two looks")
}

// Every space of the bucket comes once, those without a header among them, and nothing that is not one.
func TestNext(t *testing.T) {
	w := newWorld(t, true)
	want := []string{w.id.Owner()}
	for n := range 7 {
		id, err := NewID(w.id.tenant, ids.New([]string{domain.UserPrefix, domain.SpacePrefix}[n%2]))
		require.NoError(t, err)
		w.mem.set(id.Key("v/x/1"), nil)
		w.mem.set(id.Key("space"), nil)
		want = append(want, id.Owner())
	}
	w.mem.set("u/strange", nil)
	w.mem.set("u/usr_/space", nil)
	w.mem.set("u/"+ids.New("key")+"/space", nil)
	w.mem.set("t/"+w.id.Owner()+"/space", nil)
	var got []string
	place := ""
	for range 20 {
		id, next, found, err := w.copyOf().Next(t.Context(), w.id.tenant, place)
		require.NoError(t, err)
		if !found {
			slices.Sort(got)
			slices.Sort(want)
			require.Equal(t, want, got)
			return
		}
		got, place = append(got, id.Owner()), next
	}
	t.Fatal("it does not end")
}

func TestLease(t *testing.T) {
	w := newWorld(t, true)
	one, two := w.copyOf(), w.copyOf()
	take := func(s *Spaces) (*Lease, bool) {
		l, ok, err := s.Lease(t.Context(), "index", w.id.Owner(), time.Minute)
		require.NoError(t, err)
		return l, ok
	}
	first, ok := take(one)
	require.True(t, ok)
	require.True(t, first.Still(t.Context()))
	_, ok = take(two)
	require.False(t, ok, "one copy at a time")
	w.clock.Add(2 * time.Minute)
	require.False(t, first.Still(t.Context()), "it ended")
	second, ok := take(two)
	require.True(t, ok)
	require.False(t, first.Still(t.Context()), "it is another's")
	first.Release(t.Context())
	require.True(t, second.Still(t.Context()), "who lost it does not give back what is another's")
	w.cache.SetDown(true)
	require.False(t, second.Still(t.Context()), "what cannot be known is a no")
	_, _, err := two.Lease(t.Context(), "index", "x", time.Minute)
	require.Error(t, err)
	w.cache.SetDown(false)
	second.Release(t.Context())
	_, ok = take(one)
	require.True(t, ok)
}

func TestTell(t *testing.T) {
	w := newWorld(t, true)
	sp := w.space()
	must(t, sp, create("a", "123"))
	must(t, sp, create("b", "45"))
	for _, k := range []string{"head", "size"} {
		require.NoError(t, w.cache.Del(t.Context(), cache.Key("muninn", k, w.id.Owner())))
	}
	require.NoError(t, w.space().Tell(t.Context()))
	for k, want := range map[string]string{"head": "2", "size": `{"files":2,"bytes":5,"changed_at":"2026-03-01T12:00:00Z"}`} {
		v, ok, err := w.cache.Get(t.Context(), cache.Key("muninn", k, w.id.Owner()))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, want, v)
	}
}

// The age of what was replaced or deleted is never taken from one clock alone.
func TestRetention_ClocksThatAreWrong(t *testing.T) {
	policy := Policy{KeepFor: 90 * day, KeepCount: 1, TrashFor: 30 * day}
	pass := func(w *world, now time.Time) Retained {
		policy := policy
		policy.Now = now
		r, err := w.space().Retain(t.Context(), policy)
		require.NoError(t, err)
		return r
	}
	// The clock of this copy runs a year ahead, and it was told a time that is right.
	w := newWorld(t, true)
	sp := w.space()
	r := must(t, sp, create("a", "1"), create("b", "1"))
	must(t, sp, update(r[0].File, 1, "2"), on(domain.OpDelete, r[1].File, 1))
	right := w.clock.Now().Add(time.Hour)
	w.clock.Add(365 * day)
	require.Equal(t, Retained{}, pass(w, right))
	require.Len(t, w.has("v/"), 3)
	require.Equal(t, Retained{Purged: 1}, pass(w, right.Add(31*day)))
	require.Equal(t, Retained{Dropped: 1}, pass(w, right.Add(91*day)))

	// The writer's clock was a year behind when it replaced and deleted: a commit before says that it was not so long
	// ago.
	w = newWorld(t, true)
	sp = w.space()
	r = must(t, sp, create("a", "1"), create("b", "1"))
	now := w.clock.Now()
	w.clock.Add(-365 * day)
	must(t, sp, update(r[0].File, 1, "2"))
	must(t, sp, update(r[0].File, 2, "3"))
	must(t, sp, on(domain.OpDelete, r[1].File, 1))
	require.Equal(t, Retained{}, pass(w, now.Add(29*day)))
	require.Equal(t, Retained{Dropped: 2, Purged: 1}, pass(w, now.Add(91*day)))

	// It was a century ahead once: that does not keep for a century what others wrote after it.
	w = newWorld(t, true)
	sp = w.space()
	now = w.clock.Now()
	w.clock.Add(36500 * day)
	r = must(t, sp, create("a", "1"), create("b", "1"))
	w.clock.Add(-36500 * day)
	must(t, sp, on(domain.OpDelete, r[1].File, 1))
	require.Equal(t, Retained{}, pass(w, now.Add(29*day)))
	require.Equal(t, Retained{Purged: 1}, pass(w, now.Add(31*day)))
}

// An object that was stored in this moment is no orphan for a clock that runs ahead.
func TestRemoveOrphans_ByTheTimeItIsTold(t *testing.T) {
	w := newWorld(t, true)
	w.mem.set(w.key("v/"+ids.New("fil")+"/1-00000000"), nil)
	right := w.clock.Now().Add(time.Minute)
	w.clock.Add(day)
	_, err := w.space().Retain(t.Context(), Policy{Now: right})
	require.NoError(t, err)
	require.Len(t, w.has("v/"), 1)
	_, err = w.space().Retain(t.Context(), Policy{Now: right.Add(2 * time.Hour)})
	require.NoError(t, err)
	require.Empty(t, w.has("v/"))
}
