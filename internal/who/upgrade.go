package who

// A space is brought up to the active version of its template when it is opened.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	// activeEvery is how long the active versions are kept in memory.
	activeEvery = 30 * time.Second
	// triedAgain is how long a space that failed is left alone, unless there is a newer version by then.
	triedAgain = 10 * time.Minute
	// passing is how long it is left alone after a fault that says nothing about it.
	passing = time.Minute
)

func triedKey(owner string) string { return cache.Key("muninn", "migration_tried", owner) }

type actives struct {
	mu   sync.Mutex
	at   time.Time
	list map[string]domain.Template // by id, the versions without their steps
}

// active gives the active version of a template, and 0 when that is not known.
func (g *Gate) active(ctx context.Context, id string) int {
	v, _ := inState(g.known(ctx, id), domain.VersionActive)
	return v.Version
}

// known gives a template as it was read at most activeEvery ago.
func (g *Gate) known(ctx context.Context, id string) domain.Template {
	g.actives.mu.Lock()
	defer g.actives.mu.Unlock()
	now := g.Clock.Now()
	if g.actives.list == nil || now.Sub(g.actives.at) >= activeEvery {
		all, err := g.Templates.List(ctx)
		if err != nil {
			logx.Event(ctx, "muninn.template.versions_not_read", logx.ErrorKind("store"))
			return g.actives.list[id]
		}
		list := map[string]domain.Template{}
		for _, t := range all {
			list[t.ID] = t
		}
		g.actives.list, g.actives.at = list, now
	}
	return g.actives.list[id]
}

// forgetActive makes the next look read the versions again: one was published here.
func (g *Gate) forgetActive() {
	g.actives.mu.Lock()
	defer g.actives.mu.Unlock()
	g.actives.list = nil
}

// opened brings a space that is opened up to the active version of its template, before it is served. It never stands
// in the way of the request: what cannot be brought up now is served as it is. A space whose hint agrees with its
// state and is up to date costs nothing.
func (g *Gate) opened(ctx context.Context, id space.ID, h space.Header) error {
	if h.Template == nil {
		return nil
	}
	st, err := g.stateFor(ctx, id, h)
	if err != nil || st.Head == 0 {
		return ctx.Err() // the request says what is wrong with the space
	}
	if agrees(h, st) {
		to := g.active(ctx, st.Template.ID)
		if st.Template.Version >= to || g.tried(ctx, id.Owner(), to) {
			return nil
		}
	}
	_, err = g.once(ctx, id.Owner(), func(ctx context.Context) (space.Header, error) {
		h, err := space.ReadHeader(ctx, g.Spaces.Objects, id)
		if err != nil {
			return h, err
		}
		return h, g.bringUp(ctx, id, h)
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		logx.Event(ctx, "muninn.space.not_brought_up", logx.ID(id.Owner()), logx.ErrorKind("template"))
	}
	return nil
}

// tried says whether this version failed for the space a moment ago.
func (g *Gate) tried(ctx context.Context, owner string, to int) bool {
	v, found, err := g.Spaces.Cache.Get(ctx, triedKey(owner))
	return err == nil && found && v == strconv.Itoa(to)
}

// bringUp mends the hint of the header and runs every version that the space has not reached, each in a commit of its
// own, up to the active one.
func (g *Gate) bringUp(ctx context.Context, id space.ID, h space.Header) error {
	sp := g.Spaces.Space(id, h)
	st, err := sp.State(ctx)
	if err != nil {
		return err
	}
	// A space that is not whole is left to its making.
	if st.Head == 0 {
		return nil
	}
	if h, err = g.mend(ctx, id, h, st, nil); err != nil {
		return err
	}
	tpl := st.Template.ID
	if tpl == "" {
		return nil
	}
	to := g.active(ctx, tpl)
	reached := st.Template.Version
	if reached >= to || g.tried(ctx, id.Owner(), to) {
		return nil
	}
	file, alter := g.Files.Version(tpl)
	failed := 0 // the version that could not be run
	versions := g.known(ctx, tpl).Versions
	for v := domain.NextVersion(versions, reached, to); v != 0 && err == nil; v = domain.NextVersion(versions, reached, to) {
		ref := domain.TemplateRef{ID: tpl, Version: v}
		var steps []domain.Step
		if steps, err = g.Templates.Steps(ctx, ref); err == nil {
			_, err = space.MigrateFrom(ctx, sp, reached, ref, steps, file, alter)
		}
		if err == nil {
			reached = v
		} else {
			failed = v
		}
	}
	// The hint and the mark are written also when the time of the making is what ran out.
	after, stop := context.WithTimeout(context.WithoutCancel(ctx), markWithin)
	defer stop()
	var mark *Failed
	if why := failure(ctx, err); why != "" {
		mark = &Failed{failed, why}
		g.failedOn(after, id, tpl, failed, to)
	} else if err != nil && ctx.Err() == nil {
		// A passing fault: a short wait, so that not every request tries again for as long as it lasts.
		if e := g.Spaces.Cache.Set(after, triedKey(id.Owner()), strconv.Itoa(to), passing); e != nil {
			logx.Event(after, "muninn.template.mark_not_written", logx.ID(tpl), logx.ErrorKind("cache"))
		}
	}
	// One that was marked and is brought up now: a pass looks whether another is left, and ends the alert if none is.
	if err == nil && markedFailed(h) {
		if e := g.askCatchUp(after, tpl); e != nil {
			return e
		}
	}
	// What the commits say now, also where another copy went further; else what was seen here.
	now, e := sp.State(after)
	if e != nil {
		now = st.Clone()
		now.Template.Version = reached
	}
	if _, e := g.mend(after, id, h, now, mark); e != nil {
		return e
	}
	return err
}

// markWithin is how long writing down a failure may take.
const markWithin = 5 * time.Second

// Failed is what the header says of a space that could not be brought up: ids and a fixed word, never anything of
// what the space holds.
type Failed struct {
	Version int    `json:"version"`
	Reason  string `json:"reason"`
}

// failure is the word for why a version was not run, and nothing where it says nothing about the space: a store that
// was away, or a service that stops, is tried again at the next opening.
func failure(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		return "timeout"
	case ctx.Err() != nil:
		return ""
	}
	var e *errs.Error
	if !errors.As(err, &e) {
		return "internal"
	}
	switch {
	// Not passing: the container can never hold this version's table.
	case e.Details["reason"] == "never_fits":
		return "too_large"
	case e.Status == 503:
		return ""
	case e.Details["reason"] == "too_many_files":
		return "too_many_files"
	case e.Code == "sql_timeout":
		return "timeout"
	case strings.HasPrefix(e.Code, "sql_"):
		return "sql_error"
	case e.Code == "file_too_large" || e.Code == "space_full" || e.Code == "too_large":
		return "too_large"
	case e.Code == "version_conflict":
		return "conflict"
	}
	return "internal"
}

// failedOn leaves the space alone for a while and raises the alert of the version, once.
func (g *Gate) failedOn(ctx context.Context, id space.ID, tpl string, version, to int) {
	if err := g.Spaces.Cache.Set(ctx, triedKey(id.Owner()), strconv.Itoa(to), triedAgain); err != nil {
		logx.Event(ctx, "muninn.template.mark_not_written", logx.ID(tpl), logx.ErrorKind("cache"))
	}
	g.alertNotBroughtUp(ctx, tpl, version)
}

// The alert of spaces that could not be brought up has a key of its own: that of a template from which no new space
// is made begins and ends at other times.
const notBroughtUpKey = "muninn.template.not_brought_up."

func alertedKey(tpl string, version int) string {
	return cache.Key("muninn", "migration_alerted", tpl, strconv.Itoa(version))
}

// raisedKey says that the alert of a template's failed spaces stands.
func raisedKey(tpl string) string { return cache.Key("muninn", "migration_alert", tpl) }

// alertNotBroughtUp raises the alert of a version, once.
func (g *Gate) alertNotBroughtUp(ctx context.Context, tpl string, version int) {
	mark := alertedKey(tpl, version)
	first, err := g.Spaces.Cache.SetNX(ctx, mark, "1", alertLife)
	if err == nil && !first {
		return
	}
	err = g.Queue.Publish(ctx, alertRaised, muninn, map[string]any{"key": notBroughtUpKey + tpl, "severity": "critical",
		"data": map[string]any{"template": tpl, "version": version}})
	if err == nil {
		err = g.Spaces.Cache.Set(ctx, raisedKey(tpl), "1", alertLife)
	} else {
		logx.Event(ctx, "muninn.event.not_told", logx.ID(tpl), logx.ErrorKind("queue"))
		err = g.Spaces.Cache.Del(ctx, mark) // told again by the next that fails
	}
	if err != nil {
		logx.Event(ctx, "muninn.template.mark_not_written", logx.ID(tpl), logx.ErrorKind("cache"))
	}
}

// allBroughtUp ends the alert of a template, if one stands: a pass has found no space that is marked as failed.
func (g *Gate) allBroughtUp(ctx context.Context, t domain.Template) error {
	if _, stands, err := g.Spaces.Cache.Get(ctx, raisedKey(t.ID)); err != nil || !stands {
		return err
	}
	if err := g.Queue.Publish(ctx, alertCleared, muninn, map[string]any{"key": notBroughtUpKey + t.ID}); err != nil {
		return err
	}
	var failed []error
	for _, v := range t.Versions {
		failed = append(failed, g.Spaces.Cache.Del(ctx, alertedKey(t.ID, v.Version)))
	}
	return errors.Join(append(failed, g.Spaces.Cache.Del(ctx, raisedKey(t.ID)))...)
}
