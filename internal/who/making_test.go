package who

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

const (
	raised  = "odin.muninn.alert.raised"
	cleared = "odin.muninn.alert.cleared"
)

// alerts gives the data of the messages of a subject so far.
func (w *world) alerts(subject string) []map[string]any {
	w.t.Helper()
	out := []map[string]any{}
	for _, m := range w.queue.Sent(subject) {
		var one map[string]any
		require.NoError(w.t, json.Unmarshal(m.Data, &one))
		out = append(out, one)
	}
	return out
}

// A template that stops working, or that a setting made lower than what it needs, locks nobody out: the owner is told
// so, the admin is told which and why, and the next request starts from what is the default then.
func TestNewSpace_BegunIsNeverLocked(t *testing.T) {
	for why, fault := range map[string]error{
		"sql_refused":    errs.New("sql_refused", map[string]any{"reason": "constraint", "statement": 1}),
		"sql_timeout":    errs.New("sql_timeout"),    // muninn.sql.exec_ms was lowered
		"file_too_large": errs.New("file_too_large"), // muninn.table.max_mb or muninn.file.max_mb was
		"space_full":     errs.New("space_full"),     // muninn.space.max_mb was
		"internal_error": errors.New("a fault with the word " + hidden),
	} {
		t.Run(why, func(t *testing.T) {
			w := newWorld(t)
			first := w.template("first", domain.ForUser, true)
			w.templates.SetFaultOf(first.ID, fault)
			u, g := w.user(), w.gate()
			look := func() error { _, err := g.Resolve(t.Context(), signedIn(u), "me", true); return err }
			for range 2 {
				require.Empty(t, refused(t, look(), "space_not_made"), "nothing of the template is told")
				w.clock.Add(time.Second)
			}
			alert := map[string]any{"key": "muninn.template.failed." + first.ID, "severity": "critical",
				"data": map[string]any{"template": first.ID, "version": 1.0, "code": why}}
			require.Equal(t, []map[string]any{alert}, w.alerts(raised), "not for each request")
			w.clock.Add(time.Minute)
			require.Error(t, look())
			require.Equal(t, []map[string]any{alert, alert}, w.alerts(raised), "but again as long as it lasts")
			require.EqualValues(t, 3, g.TemplateFailures())
			require.Equal(t, first.ID, w.headerOf(u).Template.ID)
			_, err := g.Resolve(t.Context(), member("owner"), u, true)
			require.Equal(t, "space_not_found", code(err))
			require.Empty(t, w.alerts(cleared))
			require.Empty(t, w.queue.Sent(spaceCreated))

			second := w.template("second", domain.ForUser, true)
			paths, has := w.holds(g, signedIn(u), "me")
			require.Equal(t, made, paths)
			require.Equal(t, domain.TemplateRef{ID: second.ID, Version: 1}, has)
			require.Len(t, w.queue.Sent(spaceCreated), 1)
			require.Equal(t, []map[string]any{{"key": "muninn.template.failed." + first.ID}}, w.alerts(cleared))
			// It is a space like any other now, whatever its header names.
			paths, _ = w.holds(w.gate(), member("owner"), u)
			require.Equal(t, made, paths)
			require.Len(t, w.mem.under("/log/"), 1)
		})
	}
}

// The admin sets the template right, or the setting: the same template makes the space then.
func TestNewSpace_TheTemplateWorksAgain(t *testing.T) {
	w := newWorld(t)
	first := w.template("first", domain.ForUser, true)
	w.templates.SetFaultOf(first.ID, errs.New("sql_timeout"))
	u, g := w.user(), w.gate()
	_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	refused(t, err, "space_not_made")
	w.templates.SetFaultOf(first.ID, nil)
	_, has := w.holds(g, signedIn(u), "me")
	require.Equal(t, first.ID, has.ID)
	require.Len(t, w.alerts(cleared), 1)
	w.holds(g, signedIn(w.user()), "me")
	require.Len(t, w.alerts(cleared), 1)
}

// The admin takes the default away and sets no other: the space is empty then, for good and for everybody.
func TestNewSpace_BegunAndNoDefaultLeft(t *testing.T) {
	w := newWorld(t)
	first := w.template("first", domain.ForUser, true)
	w.templates.SetFaultOf(first.ID, errs.New("sql_refused", map[string]any{"reason": "constraint"}))
	u, g := w.user(), w.gate()
	_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	refused(t, err, "space_not_made")
	_, err = g.ChangeTemplate(t.Context(), member("admin"), first.ID, domain.TemplateRequest{Version: 1, Default: p(false)})
	require.NoError(t, err)
	for range 2 {
		paths, has := w.holds(g, signedIn(u), "me")
		require.Empty(t, paths)
		require.Zero(t, has)
	}
	require.Len(t, w.queue.Sent(spaceCreated), 1)
	r, err := open(w.gate(), member("owner"), u, Opening{Route: route, Whole: true})
	require.NoError(t, err)
	list, err := r.Commits(t.Context(), 0, 1, 1)
	require.NoError(t, err)
	b, err := json.Marshal(list[0].Changes)
	require.NoError(t, err)
	require.JSONEq(t, `[{"op":"template"}]`, string(b), "made from none")

	// A default that comes later is for those who come later.
	w.template("later", domain.ForUser, true)
	paths, _ := w.holds(g, signedIn(u), "me")
	require.Empty(t, paths)
	a, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	require.NoError(t, err)
	wr, err := a.Write()
	require.NoError(t, err)
	_, _, err = wr.Commit(t.Context(), []space.Change{put("notes/mine.md", "x")})
	require.NoError(t, err)
}

// What passes by itself is no failure of the template: nothing is counted, and nobody is told.
func TestNewSpace_WhatPassesIsNoFailure(t *testing.T) {
	w := newWorld(t)
	first := w.template("first", domain.ForUser, true)
	u, g := w.user(), w.gate()
	for _, passing := range []error{errs.New("store_unavailable", map[string]any{"reason": "busy"}), errs.New("cache_unavailable"),
		errs.New("key_service_unavailable")} {
		w.templates.SetFaultOf(first.ID, passing)
		_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
		require.ErrorIs(t, err, passing)
	}
	require.Zero(t, g.TemplateFailures())
	require.Empty(t, w.alerts(raised))
}

// However many ask at once, in one copy and in two, the tables are made once.
func TestNewSpace_MadeOnce(t *testing.T) {
	w := newWorld(t)
	w.template("first", domain.ForUser, true)
	a, b := w.gate(), w.gate()
	b.Spaces.Cache = a.Spaces.Cache // as the copies of a service have it
	for i := range 20 {
		u := w.user()
		var wg sync.WaitGroup
		for j := range 16 {
			g := a
			if j%2 == 1 {
				g = b
			}
			wg.Go(func() {
				if _, err := g.Resolve(context.Background(), signedIn(u), "me", true); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		require.Equal(t, i+1, w.templates.Made())
	}
	require.Len(t, w.queue.Sent(spaceCreated), 20)
}

// Those who ask in the same copy wait for its making itself, and not for the mark: here nobody waits for that one.
func TestNewSpace_OneMakingInACopy(t *testing.T) {
	w := newWorld(t)
	g, u := w.gate(), w.user()
	g.patience = time.Nanosecond
	begun, others := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := g.once(context.Background(), u, func(context.Context) (space.Header, error) {
			close(begun)
			<-others
			return space.Header{Owner: u}, nil
		})
		first <- err
	}()
	<-begun
	// The first goes on once the second waits.
	h, err := g.once(&waiting{Context: context.Background(), now: sync.OnceFunc(func() { close(others) })}, u,
		func(context.Context) (space.Header, error) { return space.Header{}, errors.New("a second making") })
	require.NoError(t, err)
	require.Equal(t, u, h.Owner)
	require.NoError(t, <-first)
}

// waiting tells when somebody waits for its end.
type waiting struct {
	context.Context
	now func()
}

func (w *waiting) Done() <-chan struct{} { w.now(); return w.Context.Done() }

// Another copy makes the space and does not come to an end: who asks here is told to come again, and makes nothing.
func TestNewSpace_BeingMadeElsewhere(t *testing.T) {
	w := newWorld(t)
	w.template("first", domain.ForUser, true)
	g, u := w.gate(), w.user()
	g.patience = time.Nanosecond
	require.NoError(t, g.Spaces.Cache.Set(t.Context(), makingKey(u), "another", makingLife))
	_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	require.Equal(t, map[string]any{"reason": "busy"}, refused(t, err, "store_unavailable"))
	require.Zero(t, w.templates.Made())
	require.Empty(t, w.alerts(raised))
	// That copy died. Its mark ends by itself.
	w.clock.Add(makingLife)
	w.holds(g, signedIn(u), "me")
	_, there, err := g.Spaces.Cache.Get(t.Context(), makingKey(u))
	require.NoError(t, err)
	require.False(t, there)
}

// Who asked first goes away. The space is made all the same, without another request.
func TestNewSpace_TheFirstCallerLeaves(t *testing.T) {
	w := newWorld(t)
	w.template("first", domain.ForUser, true)
	ctx, leave := context.WithCancel(t.Context())
	gone := make(chan struct{})
	w.templates.Before = func(call string) {
		if call == "steps" { // it is begun, and nothing is made yet
			leave()
			select {
			case <-gone:
			case <-time.After(10 * time.Second): // the caller waits for this: the test then fails below
			}
		}
	}
	u := w.user()
	_, err := w.gate().Resolve(ctx, signedIn(u), "me", true)
	require.ErrorIs(t, err, context.Canceled)
	close(gone)
	require.Eventually(t, func() bool { return len(w.queue.Sent(spaceCreated)) == 1 }, time.Minute, time.Millisecond)
	require.Equal(t, 1, w.templates.Made())
	require.Len(t, w.mem.under("/"+u+"/log/"), 1)
}

// A making ends with the service, and by itself: nothing is made without an end.
func TestNewSpace_AMakingEnds(t *testing.T) {
	for _, by := range []string{"the service", "its time"} {
		w := newWorld(t)
		w.template("first", domain.ForUser, true)
		life, end := context.WithCancel(t.Context())
		g := w.gate()
		g.Life = life
		if by == "its time" {
			g.within = time.Nanosecond
		}
		w.templates.Before = func(call string) {
			if call == "steps" && by == "the service" {
				end()
			}
		}
		_, err := g.Resolve(t.Context(), signedIn(w.user()), "me", true)
		require.Equal(t, map[string]any{"reason": "busy"}, refused(t, err, "store_unavailable"), by)
		require.Empty(t, w.mem.under("/log/"), by)
		require.Empty(t, w.alerts(raised), by)
		end()
	}
}

// A panic while a space is made is the error of who waits, not the end of the program.
func TestNewSpace_APanicIsAnError(t *testing.T) {
	w := newWorld(t)
	w.template("first", domain.ForUser, true)
	w.templates.Before = func(call string) {
		if call == "steps" {
			panic("secret")
		}
	}
	g, u := w.gate(), w.user()
	log := captured(t)
	_, err := g.Resolve(t.Context(), signedIn(u), "me", true)
	refused(t, err, "internal_error")
	require.Contains(t, log.String(), "muninn.space.making_panicked")
	require.NotContains(t, log.String(), "secret")
	w.templates.Before = nil
	w.holds(g, signedIn(u), "me")
}

// A shared space whose template fails is not reached. The admin is told, and may remove it and take another template.
func TestShared_TemplateFails(t *testing.T) {
	w := newShared(t)
	usual, other := w.template("usual", domain.ForShared, true), w.template("other", domain.ForShared, false)
	w.templates.SetFaultOf(usual.ID, errs.New("file_too_large"))
	_, err := w.g.AddShared(t.Context(), w.admin, named("docs", true, nil, nil))
	refused(t, err, "space_not_made")
	require.Equal(t, "muninn.template.failed."+usual.ID, w.alerts(raised)[0]["key"])
	rows, err := w.table.Rows(t.Context())
	require.NoError(t, err)
	w.clock.Add(finishAfter)
	require.Error(t, w.g.SweepShared(t.Context()))
	require.Empty(t, w.may(member("reader"), rows[0].ID))
	require.NoError(t, w.g.RemoveShared(t.Context(), w.admin, rows[0].ID))
	again := named("docs", true, nil, nil)
	again.TemplateID = &other.ID
	row, err := w.g.AddShared(t.Context(), w.admin, again)
	require.NoError(t, err)
	paths, has := w.holds(w.g, member("reader"), row.ID)
	require.Equal(t, made, paths)
	require.Equal(t, other.ID, has.ID)

	// Or the setting is raised again: the sweep finishes what was begun.
	_, err = w.g.AddShared(t.Context(), w.admin, named("more", true, nil, nil))
	refused(t, err, "space_not_made")
	w.templates.SetFaultOf(usual.ID, nil)
	w.clock.Add(finishAfter)
	require.NoError(t, w.g.SweepShared(t.Context()))
	rows, err = w.table.Rows(t.Context())
	require.NoError(t, err)
	for _, r := range rows {
		if r.Name == "more" {
			_, has = w.holds(w.g, member("reader"), r.ID)
			require.Equal(t, usual.ID, has.ID)
		}
	}
}

// A making that ends at its time is busy for who waits. The third in a row raises the alert, and one that works ends it.
func TestNewSpace_EndsAtItsTimeThreeTimes(t *testing.T) {
	w := newWorld(t)
	first := w.template("first", domain.ForUser, true)
	g := w.gate()
	g.within = 100 * time.Millisecond
	w.templates.Before = func(call string) {
		if call == "steps" {
			time.Sleep(200 * time.Millisecond)
		}
	}
	for n := 1; n <= 3; n++ {
		require.Empty(t, w.alerts(raised), "before the making %d", n)
		_, err := g.Resolve(t.Context(), signedIn(w.user()), "me", true)
		require.Equal(t, map[string]any{"reason": "busy"}, refused(t, err, "store_unavailable"))
		g.Wait()
	}
	require.Len(t, w.alerts(raised), 1)
	require.Equal(t, "muninn.template.failed."+first.ID, w.alerts(raised)[0]["key"])
	require.EqualValues(t, 3, g.TemplateFailures())
	w.templates.Before = nil
	g.within = 0
	w.holds(g, signedIn(w.user()), "me")
	require.Len(t, w.alerts(cleared), 1)
}
