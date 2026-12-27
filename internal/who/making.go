package who

// How a space that is begun comes to be finished: by one making at a time, which goes
// on when the caller who asked for it goes away, and which never locks the space when it fails.

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	alertRaised  = alert.Raised
	alertCleared = alert.Cleared
	alertKey     = "muninn.template.failed."

	// makingWithin is how long one making may take, with its waiting for others.
	makingWithin = 20 * time.Second
	// slowInARow is how many makings in a row end at that time before the alert is raised.
	slowInARow = 3
	// makingPatience is how long one waits for another copy that makes the same space.
	makingPatience = 10 * time.Second
	// makingLife is how long the mark of a copy that died stands: longer than a making.
	makingLife = 25 * time.Second
	// askAgain is how long one waits before looking at another copy's mark again.
	askAgain = 50 * time.Millisecond

	// alertAgain is how often the same failure is told again, alertLife how long it is remembered to tell its end.
	alertAgain = time.Minute
	alertLife  = 14 * 24 * time.Hour
)

// making is one making of a space. header and err are set before done is closed.
type making struct {
	done   chan struct{}
	header space.Header
	err    error
}

// lifetime ends with the service, and has the values of the request that began the work.
type lifetime struct {
	context.Context
	request context.Context
}

func (l lifetime) Value(key any) any {
	if v := l.Context.Value(key); v != nil {
		return v
	}
	return l.request.Value(key)
}

func or(set, usual time.Duration) time.Duration {
	if set == 0 {
		return usual
	}
	return set
}

func makingKey(owner string) string { return cache.Key("muninn", "making", owner) }

// once runs work for a space unless this copy already does, and gives what comes of it. work looks first whether the
// space is finished by now. That the caller goes away ends the waiting, not the work.
func (g *Gate) once(ctx context.Context, owner string, work func(context.Context) (space.Header, error)) (space.Header, error) {
	if err := ctx.Err(); err != nil {
		return space.Header{}, err
	}
	g.makingMu.Lock()
	m := g.makings[owner]
	if m == nil {
		if g.makings == nil {
			g.makings = map[string]*making{}
		}
		m = &making{done: make(chan struct{})}
		g.makings[owner] = m
		g.running.Go(func() { g.run(ctx, owner, m, work) })
	}
	g.makingMu.Unlock()
	select {
	case <-m.done:
		return m.header, m.err
	case <-ctx.Done():
		return space.Header{}, ctx.Err()
	}
}

// Wait returns when no making runs any more. It is called after Life has ended.
func (g *Gate) Wait() { g.running.Wait() }

func (g *Gate) run(request context.Context, owner string, m *making, work func(context.Context) (space.Header, error)) {
	life := g.Life
	if life == nil {
		life = context.Background()
	}
	ctx, stop := context.WithTimeout(lifetime{life, request}, or(g.within, makingWithin))
	defer stop()
	defer func() {
		if recover() != nil {
			logx.Event(ctx, "muninn.space.making_panicked", logx.ID(owner), logx.ErrorKind("panic"))
			m.header, m.err = space.Header{}, errs.New("internal_error")
		}
		g.makingMu.Lock()
		delete(g.makings, owner)
		g.makingMu.Unlock()
		close(m.done)
	}()
	leave, err := g.alone(ctx, owner)
	if err == nil {
		defer leave()
		m.header, err = work(ctx)
	}
	if err != nil && ctx.Err() != nil {
		err = unavailable("busy") // it was the time of the making that ended, not that of who waits
	}
	m.err = err
}

// alone waits until no other copy makes the space. It saves work and guards nothing: that a space is made once is
// said by its first commit. So it does not matter when the cache is away, or when a mark ends too early.
func (g *Gate) alone(ctx context.Context, owner string) (leave func(), err error) {
	key, mine := makingKey(owner), rand.Text()
	patience := time.NewTimer(or(g.patience, makingPatience))
	defer patience.Stop()
	for {
		got, err := g.Spaces.Cache.SetNX(ctx, key, mine, makingLife)
		if err != nil {
			return func() {}, nil
		}
		if got {
			break
		}
		select {
		case <-patience.C:
			return nil, unavailable("busy")
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(askAgain):
		}
	}
	return func() {
		// Also when the making has ended for its time: else the next would wait for nobody.
		ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		if now, _, err := g.Spaces.Cache.Get(ctx, key); err == nil && now == mine {
			_ = g.Spaces.Cache.Del(ctx, key) // it ends by itself
		}
	}, nil
}

// makeUser makes the space of a user who is there, or finishes what an earlier making left: from what is the default
// now. The header may name another template, one that has failed; it is not written twice.
func (g *Gate) makeUser(ctx context.Context, id space.ID) (space.Header, error) {
	owner := id.Owner()
	if err := g.notDeleted(ctx, owner); err != nil {
		return space.Header{}, err
	}
	if _, err := g.published(ctx, owner); err != nil {
		return space.Header{}, err
	}
	h, err := space.ReadHeader(ctx, g.Spaces.Objects, id)
	missing := errs.Is(err, "not_found")
	if err != nil && !missing {
		return h, err
	}
	if !missing {
		if whole, err := g.Spaces.Space(id, h).Whole(ctx, h); err != nil || whole {
			return h, err
		}
	}
	from, err := g.start(ctx, domain.ForUser, "")
	if err != nil {
		return space.Header{}, err
	}
	if missing {
		if h, err = g.Creator.CreateFrom(ctx, id, from); errors.Is(err, space.ErrNotOpened) {
			there, e := g.recorded(ctx, owner)
			if e != nil {
				return h, e
			}
			return h, g.notOpened(ctx, owner, !there, err)
		} else if err != nil {
			return h, err
		}
		if err := g.stillThere(ctx, owner); err != nil {
			return h, err
		}
	}
	did := h.Template == nil // the header is all there is to an empty space
	if !did {
		did, err = g.finish(ctx, g.Spaces.Space(id, h), domain.ForUser, from)
		h = g.made(ctx, id, h)
	}
	if did {
		g.tellMade(ctx, owner)
	}
	return h, err
}

// made writes into the header what the making has reached, also when it failed on the way. A write that does not
// arrive is made good when the space is next opened.
func (g *Gate) made(ctx context.Context, id space.ID, h space.Header) space.Header {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), markWithin) // its own time may be over
	defer stop()
	st, err := g.Spaces.Space(id, h).State(ctx)
	if err == nil && st.Head > 0 {
		h, err = g.mend(ctx, id, h, st, nil)
	}
	if err != nil {
		logx.Event(ctx, "muninn.space.hint_not_written", logx.ID(id.Owner()), logx.ErrorKind("store"))
	}
	return h
}

// finish writes the first commit of a space that was begun, from the versions of a template or from none, and says
// whether this call was the one that did. Nobody but the caller knows of the space until then.
func (g *Gate) finish(ctx context.Context, sp *space.Space, use string, from *space.Template) (did bool, err error) {
	if from == nil {
		if did, err = space.Begin(ctx, sp, domain.TemplateRef{}, nil, nil); did {
			g.works(ctx, use)
		}
		return did, err
	}
	file, alter := g.Files.Making(from.ID), g.Files.Altering(from.ID)
	t, err := g.template(ctx, from.ID)
	if err != nil {
		return false, g.notApplied(ctx, use, domain.TemplateRef{ID: from.ID, Version: from.Version}, err)
	}
	for reached, v := 0, domain.NextVersion(t.Versions, 0, from.Version); v != 0; v = domain.NextVersion(t.Versions, reached, from.Version) {
		ref := domain.TemplateRef{ID: from.ID, Version: v}
		steps, err := g.Templates.Steps(ctx, ref)
		switch {
		case err != nil:
		case reached == 0:
			if did, err = space.Begin(ctx, sp, ref, steps, file); err == nil && !did {
				return false, nil // another did, from whatever template
			}
		default:
			_, err = space.MigrateFrom(ctx, sp, reached, ref, steps, file, alter)
		}
		if err != nil {
			return did, g.notApplied(ctx, use, ref, err)
		}
		reached = v
	}
	g.works(ctx, use)
	return did, nil
}

// TemplateFailures is how often a template could not be applied since this copy started.
func (g *Gate) TemplateFailures() int64 { return g.failures.Load() }

// notApplied is what the caller is told when a template cannot be applied. What passes by itself is told as it is.
// All else is a fault of the installation: it is counted and the admin is told, and what the template holds is told
// to nobody. The next request begins again.
func (g *Gate) notApplied(ctx context.Context, use string, ref domain.TemplateRef, err error) error {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			g.tooSlow(ctx, use, ref)
		}
		return ctx.Err()
	}
	code := "internal_error"
	var e *errs.Error
	if errors.As(err, &e) {
		switch {
		case e.Status == 503:
			return err
		case e.Code == "version_conflict":
			return unavailable("busy")
		}
		code = e.Code
	}
	g.failures.Add(1)
	logx.Event(ctx, "muninn.template.not_applied", logx.ID(ref.ID), logx.ErrorKind("template"))
	g.fails(ctx, use, ref, code)
	return errs.New("space_not_made")
}

// slowKey holds which template the last makings for this use ended for at their time, and how many in a row.
func slowKey(use string) string { return cache.Key("muninn", "template_slow", use) }

// tooSlow counts a making that ran out of its time. One is a slow moment, and the user tries again; the third in a row
// is told like a template that fails, since no user would get a space.
func (g *Gate) tooSlow(ctx context.Context, use string, ref domain.TemplateRef) {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second) // the time of the making is over
	defer stop()
	g.failures.Add(1)
	logx.Event(ctx, "muninn.template.too_slow", logx.ID(ref.ID), logx.ErrorKind("template"))
	mark, _, _ := g.Spaces.Cache.Get(ctx, slowKey(use))
	id, count, _ := strings.Cut(mark, " ")
	n, _ := strconv.Atoi(count)
	if id != ref.ID {
		n = 0
	}
	if n++; n >= slowInARow {
		g.fails(ctx, use, ref, "timeout")
	}
	if err := g.Spaces.Cache.Set(ctx, slowKey(use), ref.ID+" "+strconv.Itoa(n), alertLife); err != nil {
		logx.Event(ctx, "muninn.template.mark_not_written", logx.ID(ref.ID), logx.ErrorKind("cache"))
	}
}

// failedKey holds which template failed last for this use, and when that was told.
func failedKey(use string) string { return cache.Key("muninn", "template_failed", use) }

// fails raises the alert of a template: again as long as it lasts, but not for every user who comes. When the cache
// does not say what was told, it is told.
func (g *Gate) fails(ctx context.Context, use string, ref domain.TemplateRef, code string) {
	now := g.Clock.Now()
	mark, _, _ := g.Spaces.Cache.Get(ctx, failedKey(use))
	id, at, _ := strings.Cut(mark, " ")
	ms, _ := strconv.ParseInt(at, 10, 64)
	if id == ref.ID && now.Sub(time.UnixMilli(ms)) < alertAgain {
		return
	}
	if id != "" && id != ref.ID {
		g.tell(ctx, alertCleared, muninn, id, map[string]any{"key": alertKey + id})
	}
	if err := g.Spaces.Cache.Set(ctx, failedKey(use), ref.ID+" "+strconv.FormatInt(now.UnixMilli(), 10), alertLife); err != nil {
		logx.Event(ctx, "muninn.template.mark_not_written", logx.ID(ref.ID), logx.ErrorKind("cache"))
	}
	g.tell(ctx, alertRaised, muninn, ref.ID, map[string]any{"key": alertKey + ref.ID, "severity": "critical",
		"data": map[string]any{"template": ref.ID, "version": ref.Version, "code": code}})
}

// works ends the alert, if there is one: spaces for this use are made again, whichever template they are made from.
func (g *Gate) works(ctx context.Context, use string) {
	_ = g.Spaces.Cache.Del(ctx, slowKey(use)) // it ends by itself
	mark, found, err := g.Spaces.Cache.GetDel(ctx, failedKey(use))
	if err != nil || !found {
		return
	}
	id, _, _ := strings.Cut(mark, " ")
	g.tell(ctx, alertCleared, muninn, id, map[string]any{"key": alertKey + id})
}
