package who

// The catch-up: every space of a template is brought to its active version, at a
// held rate, and a waiting version becomes the active one when none is left behind that is not marked as failed. All
// it goes by is in the table and in the headers, so a restart loses nothing: the next pass goes on.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	// catchUpLife is how long the lock of a copy that died stands. A pass takes it on again before a quarter of it is gone.
	catchUpLife = time.Minute
	// askedLife is how long a catch-up that was asked for is remembered while nothing runs it.
	askedLife = 14 * 24 * time.Hour
	// countEvery is after how many spaces the counters are written.
	countEvery = 100
	// failedPage is how many failed spaces one answer holds.
	failedPage = 100
)

func askedKey(tpl string) string { return cache.Key("muninn", "catchup", tpl) }

// askCatchUp says that the spaces of a template are to be brought up.
func (g *Gate) askCatchUp(ctx context.Context, tpl string) error {
	// A value of its own: a pass that runs now ends only the request that it began with.
	return g.Spaces.Cache.Set(ctx, askedKey(tpl), rand.Text(), askedLife)
}

// answered ends the request that was taken at the start of a pass, and no later one.
func (g *Gate) answered(ctx context.Context, tpl, taken string) error {
	now, found, err := g.Spaces.Cache.GetDel(ctx, askedKey(tpl))
	if err != nil || !found || now == taken {
		return err
	}
	return g.Spaces.Cache.Set(ctx, askedKey(tpl), now, askedLife)
}

// errLockLost is a pass whose lock ended or was taken: it stops, another goes on.
var errLockLost = errors.New("who: the lock of the catch-up is lost")

// holding gives what a pass asks before each space: it takes the lock on again in time, and says when it is not ours.
func (g *Gate) holding(lock, mine string) func(context.Context) error {
	renewed := g.Clock.Now()
	return func(ctx context.Context) error {
		now := g.Clock.Now()
		if now.Sub(renewed) < catchUpLife/4 {
			return nil
		}
		v, found, err := g.Spaces.Cache.Get(ctx, lock)
		if err != nil {
			return err
		}
		if !found || v != mine {
			return errLockLost
		}
		renewed = now
		return g.Spaces.Cache.Set(ctx, lock, mine, catchUpLife)
	}
}

// release ends the lock if it is still ours.
func (g *Gate) release(ctx context.Context, lock, mine string) error {
	v, found, err := g.Spaces.Cache.Get(ctx, lock)
	if err != nil || !found || v != mine {
		return err
	}
	return g.Spaces.Cache.Del(ctx, lock)
}

// CatchUp makes one pass over the spaces for every template that needs one: one with a waiting version, or one that a
// pass was asked for. It runs in one copy at a time for a template.
func (g *Gate) CatchUp(ctx context.Context) error {
	all, err := g.Templates.List(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, t := range all {
		active, there := inState(t, domain.VersionActive)
		if !there {
			continue
		}
		waiting, waits := inState(t, domain.VersionWaiting)
		taken, asked, err := g.Spaces.Cache.Get(ctx, askedKey(t.ID))
		if err != nil {
			return err
		}
		if !waits && !asked {
			continue
		}
		// What the pass is for: it changes with a publish and with a "try again".
		for_ := fmt.Sprintf("%s:%d:%d", taken, active.Version, waiting.Version)
		last, err := g.waited(ctx, t.ID)
		if err != nil {
			return err
		}
		if last.For == for_ && g.Clock.Now().Before(last.Until) {
			continue
		}
		lock, mine := cache.Key("muninn", "lock", "catchup", t.ID), rand.Text()
		got, err := g.Spaces.Cache.SetNX(ctx, lock, mine, catchUpLife)
		if err != nil {
			return err
		}
		if !got {
			continue
		}
		ref := domain.TemplateRef{ID: t.ID, Version: active.Version}
		left, marked, err := g.pass(ctx, ref, g.holding(lock, mine))
		if errors.Is(err, errLockLost) {
			logx.Event(ctx, "muninn.template.catchup_taken_over", logx.ID(t.ID), logx.ErrorKind("cache"))
			continue
		}
		if err == nil {
			err = g.waitFor(ctx, t.ID, for_, last, left)
		}
		if err == nil && marked == 0 {
			err = g.allBroughtUp(ctx, t)
		}
		if err == nil && left == 0 {
			err = g.answered(ctx, t.ID, taken)
			if err == nil && waits {
				err = g.activate(ctx, t, waiting.Version)
			}
		}
		failed = append(failed, err, g.release(context.WithoutCancel(ctx), lock, mine))
	}
	return errors.Join(failed...)
}

// While a space stays behind, the next pass waits longer each time.
const (
	behindFirst = 5 * time.Second
	behindMost  = 5 * time.Minute
)

// passWait is the wait after a pass that left a space behind.
type passWait struct {
	For   string        `json:"for"`
	Until time.Time     `json:"until"`
	Delay time.Duration `json:"delay"`
}

func waitKey(tpl string) string { return cache.Key("muninn", "catchup_wait", tpl) }

func (g *Gate) waited(ctx context.Context, tpl string) (w passWait, _ error) {
	v, found, err := g.Spaces.Cache.Get(ctx, waitKey(tpl))
	if err == nil && found && json.Unmarshal([]byte(v), &w) != nil {
		w = passWait{}
	}
	return w, err
}

func (g *Gate) waitFor(ctx context.Context, tpl, what string, last passWait, left int) error {
	if left == 0 {
		return g.Spaces.Cache.Del(ctx, waitKey(tpl))
	}
	delay := behindFirst
	if last.For == what {
		delay = min(2*last.Delay, behindMost)
	}
	b, err := json.Marshal(passWait{what, g.Clock.Now().Add(delay), delay})
	if err != nil {
		return err
	}
	return g.Spaces.Cache.Set(ctx, waitKey(tpl), string(b), 2*behindMost)
}

// activate makes a waiting version the active one. Shared spaces are few and are brought up at once.
func (g *Gate) activate(ctx context.Context, t domain.Template, n int) error {
	// Asked for first: where that fails the version stays waiting, and the next pass does both.
	if t.For == domain.ForShared {
		if err := g.askCatchUp(ctx, t.ID); err != nil {
			return err
		}
	}
	done, err := g.Templates.Move(ctx, domain.TemplateRef{ID: t.ID, Version: n}, domain.VersionWaiting, domain.VersionActive, g.Clock.Now(), "")
	if err != nil || !done {
		return err
	}
	g.forgetActive()
	g.audit(ctx, muninn, versionKind, t.ID)
	return nil
}

// pass brings every space of the template to the version. left is how many are behind and not marked as failed: what
// kept them says nothing about them, so the next pass tries again.
func (g *Gate) pass(ctx context.Context, ref domain.TemplateRef, held func(context.Context) error) (left int, marked int64, _ error) {
	g.forgetActive()
	var done, failed, seen int64
	count := func() error { return g.Templates.Count(ctx, ref, done, failed) }
	var each time.Duration
	if g.CatchUpRate != nil {
		if r := g.CatchUpRate(); r > 0 {
			each = time.Second / time.Duration(r)
		}
	}
	for place := ""; ; {
		if err := ctx.Err(); err != nil {
			return left, failed, err
		}
		id, next, found, err := g.Spaces.Next(ctx, g.Tenant, place)
		if err != nil {
			return left, failed, err
		}
		if !found {
			return left, failed, count()
		}
		place = next
		if err := held(ctx); err != nil {
			return left, failed, err
		}
		h, err := g.hint(ctx, id)
		switch {
		case errors.Is(err, space.ErrHeader):
			// Nothing says whose it is: it counts as failed for whatever is caught up, and holds back nobody.
			failed++
			g.alertNotBroughtUp(ctx, ref.ID, ref.Version)
		case err != nil:
			return left, failed, err
		case h.Template == nil || h.Template.ID != ref.ID:
			continue
		default:
			began := time.Now()
			how, loaded, err := g.bring(ctx, id, h, ref)
			if err != nil {
				return left, failed, err
			}
			switch how {
			case hasIt:
				done++
			case couldNot:
				failed++
			case stillBehind:
				left++
			}
			if wait := each - time.Since(began); loaded && wait > 0 {
				select {
				case <-ctx.Done():
					return left, failed, ctx.Err()
				case <-time.After(wait):
				}
			}
		}
		if seen++; seen%countEvery == 0 {
			if err := count(); err != nil {
				return left, failed, err
			}
		}
	}
}

// How a pass leaves a space.
const (
	hasIt       = iota + 1 // it has the version
	couldNot               // it is marked as failed
	stillBehind            // the next pass tries again
	notCounted             // of another template, or not whole yet: its making finishes it
)

// lookedAt is how long the header of a space that has the version is believed before its state is read again. It heals
// by itself when the space is opened.
const lookedAt = 24 * time.Hour

// bring looks at one space whose header names the template. One whose header says that it has the version is believed,
// once its state was read for that version within a day. Else the space is brought up if it is behind, and the header
// is mended. loaded says that the space was read whole, which the rate counts. The error is what ends the pass.
func (g *Gate) bring(ctx context.Context, id space.ID, h space.Header, ref domain.TemplateRef) (how int, loaded bool, _ error) {
	seenKey, seenAs := cache.Key("muninn", "catchup_looked", id.Owner()), ref.ID+":"+strconv.Itoa(ref.Version)
	behind := h.Template.Version < ref.Version
	if !behind && !markedFailed(h) {
		v, found, err := g.Spaces.Cache.Get(ctx, seenKey)
		if err != nil || found && v == seenAs {
			return hasIt, false, err
		}
	}
	sp := g.Spaces.Space(id, h)
	// look reads the state, or says what that means for the pass.
	look := func() (*domain.State, int) {
		st, err := sp.State(ctx)
		switch {
		case err == nil && st.Head == 0:
			return nil, notCounted
		case err == nil:
			if h, err = g.mend(ctx, id, h, st, nil); err == nil {
				return st, 0
			}
		case !away(ctx, err):
			// Its log or its key does not read. A store that is away says nothing about the space.
			g.alertNotBroughtUp(ctx, ref.ID, ref.Version)
			mark, err := json.Marshal(Failed{ref.Version, reasonUnreadable})
			if err == nil {
				err = g.onHeader(ctx, id, func(ctx context.Context, now space.Header) error {
					_, err := g.writeHint(ctx, id, now, now.Template, mark)
					return err
				})
			}
			if err == nil {
				return nil, couldNot
			}
		}
		logx.Event(ctx, "muninn.template.space_not_read", logx.ID(id.Owner()), logx.ErrorKind("store"))
		return nil, stillBehind
	}
	// up brings the space up as opening it would, and reads the header again.
	tried := false
	up := func() (unreadable bool, _ error) {
		tried = true
		if err := g.opened(ctx, id, h); err != nil {
			return false, err
		}
		now, err := g.hint(ctx, id)
		if errors.Is(err, space.ErrHeader) {
			return true, nil
		}
		if err == nil {
			h = now
		}
		return false, err
	}
	if behind {
		if unreadable, err := up(); err != nil || unreadable {
			return couldNot, true, err
		}
	}
	st, how := look()
	if !tried && st != nil && st.Template.ID == ref.ID && st.Template.Version < ref.Version {
		if unreadable, err := up(); err != nil || unreadable {
			return couldNot, true, err
		}
		st, how = look()
	}
	switch {
	case st == nil:
		return how, true, nil
	case st.Template.ID != ref.ID:
		return notCounted, true, nil
	case st.Template.Version >= ref.Version:
		return hasIt, true, g.Spaces.Cache.Set(ctx, seenKey, seenAs, lookedAt)
	case markedFailed(h):
		return couldNot, true, nil
	}
	return stillBehind, true, nil
}

// away says whether the error is of a store that is away, or of a service that stops.
func away(ctx context.Context, err error) bool {
	var e *errs.Error
	return ctx.Err() != nil || errors.As(err, &e) && e.Status == 503
}

// hint reads a header; one that is gone is a space that is gone.
func (g *Gate) hint(ctx context.Context, id space.ID) (space.Header, error) {
	h, err := space.ReadHeader(ctx, g.Spaces.Objects, id)
	if errs.Is(err, "not_found") {
		return space.Header{}, nil
	}
	return h, err
}

func markedFailed(h space.Header) bool {
	return len(h.MigrationFailed) > 0 && string(h.MigrationFailed) != "null"
}

// StartCatchUp brings every space of a template up, without a new version.
func (g *Gate) StartCatchUp(ctx context.Context, c credential.Caller, id string) error {
	if _, err := g.template(ctx, id); err != nil {
		return err
	}
	if err := g.askCatchUp(ctx, id); err != nil {
		return err
	}
	g.audit(ctx, actorOf(c), versionKind, id)
	return nil
}

// FailedSpace is one that could not be brought up to a version: whose it is and a fixed word.
type FailedSpace struct {
	User   string `json:"user"`
	Reason string `json:"reason"`
}

// FailedSpaces gives those that a version of a template failed for, a page at a time.
func (g *Gate) FailedSpaces(ctx context.Context, id string, n int, cursor string) ([]FailedSpace, string, error) {
	t, err := g.template(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if _, err := versionOf(t, n); err != nil {
		return nil, "", err
	}
	out := []FailedSpace{}
	for place := cursor; ; {
		sid, next, found, err := g.Spaces.Next(ctx, g.Tenant, place)
		if err != nil || !found {
			return out, "", err
		}
		place = next
		h, err := g.hint(ctx, sid)
		var f Failed
		switch {
		case errors.Is(err, space.ErrHeader):
			// Nothing says whose it is, so it is listed wherever somebody looks.
			f.Reason = reasonUnreadable
		case err != nil:
			return nil, "", err
		case h.Template == nil || h.Template.ID != id || !markedFailed(h) || json.Unmarshal(h.MigrationFailed, &f) != nil || f.Version != n:
			continue
		}
		out = append(out, FailedSpace{sid.Owner(), f.Reason})
		if len(out) == failedPage {
			return out, place, nil
		}
	}
}

// Retry ends the wait of the failed spaces of a template and starts the catch-up.
func (g *Gate) Retry(ctx context.Context, c credential.Caller, id string, n int) error {
	for cursor := ""; ; {
		list, next, err := g.FailedSpaces(ctx, id, n, cursor)
		if err != nil {
			return err
		}
		for _, f := range list {
			if ids.Valid(f.User, domain.UserPrefix) || ids.Valid(f.User, domain.SpacePrefix) {
				if err := g.Spaces.Cache.Del(ctx, triedKey(f.User)); err != nil {
					return err
				}
			}
		}
		if cursor = next; cursor == "" {
			break
		}
	}
	return g.StartCatchUp(ctx, c, id)
}
