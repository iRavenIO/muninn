package index

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// Orders are the orders to build anew, and what has followed them.
type Orders interface {
	Orders(ctx context.Context) ([]domain.Order, error)
	// Change says whether the running order of this kind still had that number: else another copy has changed it.
	Change(ctx context.Context, number int64, o domain.Order, at time.Time) (bool, error)
	Followed(ctx context.Context, kind string, number int64) (map[string]bool, error)
	Follow(ctx context.Context, kind string, number int64, owner string, failed int, reason string, at time.Time) error
	Collections(ctx context.Context, number int64, owner string) (map[string]domain.Rebuilt, error)
	Note(ctx context.Context, number int64, r domain.Rebuilt, at time.Time) error
	// Refuse names an item whose text was not taken for good.
	Refuse(ctx context.Context, number int64, r domain.Rebuilt, at time.Time) error
	// Forget removes what is noted of a space that is gone.
	Forget(ctx context.Context, owner string) error
	Finish(ctx context.Context, kind string, number int64, at time.Time) error
}

// Renewer writes the embedding name and length into the templates.
type Renewer interface {
	Renew(ctx context.Context, name string, dimension int, at time.Time) (again, broken []string, err error)
}

const (
	// reindexAtOnce is how many spaces all copies together build anew at one time, so that writing and searching go on.
	reindexAtOnce = 2
	// mostTries is how often a space may fail for an unknown reason before the order gives it up.
	mostTries = 5

	firstRest   = 5 * time.Second
	restLongest = 5 * time.Minute

	renewAlert = "muninn.template.renew"
	heldAlert  = "muninn.reindex.held"
)

// Why an order is held up, and why a space or a collection failed.
const (
	heldEmbedding = "embedding"
	heldStore     = "store"
	heldName      = "no_name"
	heldFull      = "space_full"
)

func reindexWait(owner string) string { return "reindex:" + owner }

// pass is what one look over the spaces knows.
type pass struct {
	running []domain.Order
	// target is the newest running order: collections and templates follow it, once for all.
	target domain.Order
	name   string
	held   string
	// waits is that an index keeps vectors which only a name could build anew.
	waits bool
	// worked is that something was built or followed in this pass.
	worked bool
}

// vectors says whether collections and templates can be built.
func (p *pass) vectors() bool {
	return p.name != "" && p.target.Name == p.name && p.target.Dimension > 0
}

// Reindex goes once over the spaces for the orders that are running. What was built lies in the spaces and what has
// followed in the tables, so a copy that stops is gone on for, not begun again.
func (w *Worker) Reindex(ctx context.Context) error {
	if w.Orders == nil || w.pausing() {
		return nil
	}
	all, err := w.Orders.Orders(ctx)
	if err != nil {
		return err
	}
	p := &pass{name: w.Embed.Set()}
	for _, o := range all {
		if !o.Done {
			p.running = append(p.running, o)
		}
	}
	if len(p.running) == 0 {
		return nil
	}
	p.target = target(p.running, p.name)
	// After a pass that found nothing to do the next one waits, longer each time, up to restLongest. A new order or a
	// new name is looked at at once.
	key := p.name
	for _, o := range p.running {
		key += " " + o.Kind + strconv.FormatInt(o.At.UnixMilli(), 10)
	}
	if key == w.restKey && w.Clock.Now().Before(w.restUntil) {
		return nil
	}
	renewed := p.name == ""
	if err := w.aim(ctx, p); err != nil {
		return ignoreStale(err)
	}
	p.target = target(p.running, p.name)
	if p.vectors() {
		if renewed, err = w.renew(ctx, p); err != nil {
			return err
		}
		if !p.target.Counted {
			if err := w.tally(ctx, p); err != nil {
				return ignoreStale(err)
			}
		}
	}
	followed := map[string]map[string]bool{}
	for _, o := range p.running {
		if followed[o.Kind], err = w.Orders.Followed(ctx, o.Kind, o.Number); err != nil {
			return err
		}
	}
	whole := true
	err = w.each(ctx, func(id space.ID) error {
		owner := id.Owner()
		var open []domain.Order
		for _, o := range p.running {
			// Without a name only the words can be built.
			if !followed[o.Kind][owner] && (p.name != "" || o.Kind == search.ReindexAll) {
				open = append(open, o)
			}
		}
		if len(open) == 0 && p.name != "" {
			return nil
		}
		if w.left(reindexWait(owner)) {
			whole = false
			if p.held == "" {
				p.held = p.target.Held
			}
			return nil
		}
		slot, err := w.slot(ctx)
		if err != nil || slot == nil {
			whole = false
			return err // the other copies are at it
		}
		defer slot.Release(ctx)
		done, failed, reason, err := w.anew(ctx, id, p)
		if err != nil || !done {
			whole = false
			return err
		}
		p.worked = p.worked || len(open) > 0
		for _, o := range open {
			if err := w.Orders.Follow(ctx, o.Kind, o.Number, owner, failed, reason, w.Clock.Now()); err != nil {
				return err
			}
		}
		if failed == 0 && reason == "" && p.vectors() {
			w.teller().Clear(ctx, otherAlert+"."+owner)
		}
		return nil
	})
	if err != nil {
		return ignoreStale(err)
	}
	if err := w.close(ctx, p, whole && renewed); err != nil {
		return err
	}
	if p.worked || key != w.restKey {
		w.rest = 0
	}
	if !p.worked {
		w.rest = min(max(2*w.rest, firstRest), restLongest)
	}
	w.restKey, w.restUntil = key, w.Clock.Now().Add(w.rest)
	return nil
}

func ignoreStale(err error) error {
	if errors.Is(err, errStale) {
		return nil // the next pass reads the orders again
	}
	return err
}

// each calls f for every space of the installation.
func (w *Worker) each(ctx context.Context, f func(space.ID) error) error {
	for place := ""; ; {
		id, next, found, err := w.Spaces.Next(ctx, w.Tenant, place)
		if err != nil || !found {
			return err
		}
		place = next
		if w.pausing() || ctx.Err() != nil {
			return errors.Join(errStopped, ctx.Err())
		}
		if err := f(id); err != nil {
			return err
		}
	}
}

// errStale ends a pass whose order has another number by now.
var errStale = errors.New("index: the order has changed")

var errStopped = errors.New("index: the pass was stopped")

// aim learns the length of the vectors of the name, once. After the name changed the order has a new number: what was
// built with the old one is built again.
func (w *Worker) aim(ctx context.Context, p *pass) error {
	o := p.target
	if p.name == "" {
		p.held = heldName
		return nil
	}
	if o.Name == p.name && o.Dimension > 0 {
		return nil
	}
	if w.left(embedCalls) {
		p.held = heldEmbedding
		return nil
	}
	name, dimension, err := w.Embed.Learn(ctx)
	if err != nil {
		w.leave(embedCalls, 0)
		p.held = heldEmbedding
		return nil
	}
	return w.retarget(ctx, p, name, dimension)
}

func (w *Worker) retarget(ctx context.Context, p *pass, name string, dimension int) error {
	o := p.target
	was := o.Number
	if o.Name != name || o.Dimension != 0 && o.Dimension != dimension {
		o.Number, o.Counted, o.Items, o.Characters = max(w.Clock.Now().UnixMilli(), o.Number+1), false, 0, 0
	}
	o.Name, o.Dimension = name, dimension
	if met, err := w.Orders.Change(ctx, was, o, w.Clock.Now()); err != nil || !met {
		return errors.Join(err, errStaleIf(!met && err == nil))
	}
	p.target = o
	for i := range p.running {
		if p.running[i].Kind == o.Kind {
			p.running[i] = o
		}
	}
	return nil
}

// close ends the orders when everything has followed, and says why one is held up.
func (w *Worker) close(ctx context.Context, p *pass, whole bool) error {
	// A name that changed during the pass is for the next one: nothing ends with the old one.
	whole = whole && w.Embed.Set() == p.name
	for _, o := range p.running {
		if whole && (p.name != "" || o.Kind == search.ReindexAll && !p.waits) {
			if err := w.Orders.Finish(ctx, o.Kind, o.Number, w.Clock.Now()); err != nil {
				return err
			}
			logx.Event(ctx, "muninn.reindex.done")
			continue
		}
		if o.Held != p.held {
			o.Held = p.held
			if _, err := w.Orders.Change(ctx, o.Number, o, w.Clock.Now()); err != nil {
				return err
			}
		}
	}
	if p.held == heldEmbedding || p.held == heldStore || p.held == heldFull {
		w.teller().Raise(ctx, heldAlert, "warning", alert.Daily, map[string]any{"reason": p.held})
	} else if whole || p.worked {
		w.teller().Clear(ctx, heldAlert)
	}
	return nil
}

func (w *Worker) slot(ctx context.Context) (*space.Lease, error) {
	for i := range reindexAtOnce {
		l, ok, err := w.Spaces.Lease(ctx, "reindex-slot", strconv.Itoa(i), leaseLife)
		if err != nil || ok {
			return l, err
		}
	}
	return nil, nil
}

// renew writes the name and length into the templates. It is true when none has to be tried again.
func (w *Worker) renew(ctx context.Context, p *pass) (bool, error) {
	if w.Templates == nil {
		return true, nil
	}
	again, broken, err := w.Templates.Renew(ctx, p.name, p.target.Dimension, w.Clock.Now())
	if err != nil {
		return false, err
	}
	if failed := append(broken, again...); len(failed) > 0 {
		w.teller().Raise(ctx, renewAlert, "warning", alert.Daily, map[string]any{"templates": strings.Join(failed, ", ")})
	} else {
		w.teller().Clear(ctx, renewAlert)
	}
	return len(again) == 0, nil
}

// tally counts, before the first paid call, what the collections hold that is to be embedded.
func (w *Worker) tally(ctx context.Context, p *pass) error {
	o := p.target
	o.Items, o.Characters = 0, 0
	err := w.each(ctx, func(id space.ID) error {
		var items, characters int64
		// Read without the lock and the lease: a space that another works on is counted all the same.
		err := guarded(ctx, func(ctx context.Context) error {
			sp, found, err := w.enter(ctx, id)
			if err != nil || !found {
				return err
			}
			defer sp.Forget()
			// The pieces of the notes are embedded too.
			x, err := w.readIndex(ctx, sp)
			if err != nil && !errors.Is(err, errDamagedIndex) {
				return err
			}
			defer x.close()
			items += int64(x.all)
			st, err := sp.State(ctx)
			if err != nil {
				return err
			}
			for _, f := range vec.Folders(st) {
				if !f.Live() {
					continue
				}
				set, err := w.setOf(ctx, sp, id, f)
				if err == nil && set.What.Embed && set.LoadNeed() <= w.Memory() {
					if err = set.Load(ctx); err == nil {
						err = set.Live(ctx, func(it vec.Item) error {
							if it.Text != nil {
								items, characters = items+1, characters+int64(utf8.RuneCountInString(*it.Text))
							}
							return nil
						})
					}
				}
				if err != nil && unavailable(err) {
					return err
				}
			}
			return nil
		})
		// What cannot be read is not embedded either.
		if err != nil && (unavailable(err) || ctx.Err() != nil) {
			return err
		}
		o.Items, o.Characters = o.Items+items, o.Characters+characters
		return nil
	})
	if err != nil {
		return err
	}
	o.Counted = true
	p.target = o
	for i := range p.running {
		if p.running[i].Kind == o.Kind {
			p.running[i] = o
		}
	}
	met, err := w.Orders.Change(ctx, o.Number, o, w.Clock.Now())
	return errors.Join(err, errStaleIf(!met && err == nil))
}

func errStaleIf(stale bool) error {
	if stale {
		return errStale
	}
	return nil
}

// target is the order that collections and templates follow: the newest one, or, when an older one that still runs
// builds with the same name and length, that one, so that what was built under it counts for both.
func target(running []domain.Order, name string) (out domain.Order) {
	for _, o := range running {
		if o.Number > out.Number {
			out = o
		}
	}
	if out.Name != name || out.Dimension == 0 {
		return out
	}
	newest := out
	for _, o := range running {
		if o.Name == name && o.Dimension == newest.Dimension && o.Number < out.Number {
			out = o
		}
	}
	return out
}

// turn does a short piece of work on a space, alone in this copy and, by the lease, in all copies. Between two turns
// new notes and deletions have theirs.
func (w *Worker) turn(ctx context.Context, id space.ID, work func(context.Context, *space.Space, *space.Lease) error) error {
	w.one.Lock()
	defer w.one.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	lease, ok, err := w.Spaces.Lease(ctx, "index", id.Owner(), leaseLife)
	if err != nil {
		return err
	}
	if !ok {
		return errBusy
	}
	defer lease.Release(ctx)
	within, stop := context.WithTimeout(ctx, unitFor)
	defer stop()
	return guarded(within, func(ctx context.Context) error {
		sp, found, err := w.enter(ctx, id)
		if err != nil || !found {
			return err
		}
		defer sp.Forget()
		return work(ctx, sp, lease)
	})
}

// permanent gives the reason of an error that trying again does not mend, or "".
func permanent(err error) string {
	switch {
	case errors.Is(err, seal.ErrSpaceKey):
		return "key"
	case errors.Is(err, space.ErrLog):
		return "log"
	case errors.Is(err, embed.ErrInput):
		return "text_not_taken"
	case errs.Is(err, "file_too_large"):
		return "too_large"
	case errs.Is(err, "space_full"):
		return "space_full"
	case errs.Is(err, "internal_error"):
		return "damaged"
	}
	return ""
}

// anew goes on with one space: its search index, then its collections. done is false when something is left for
// another look, failed is how many collections cannot be built, reason why the space cannot.
func (w *Worker) anew(ctx context.Context, id space.ID, p *pass) (done bool, failed int, reason string, err error) {
	owner := id.Owner()
	indexed := false
	err = w.turn(ctx, id, func(ctx context.Context, sp *space.Space, lease *space.Lease) error {
		_, more, err := w.words(ctx, sp, id, lease)
		if errs.Is(err, "file_too_large") {
			return w.full(ctx, owner, err) // it will not get smaller by being tried again
		}
		if err != nil || more {
			return errors.Join(err, errChangedIf(more))
		}
		indexed = true
		if p.name == "" {
			// The words could be built, but an index with vectors is kept as it is until there is a name again.
			x, err := w.readIndex(ctx, sp)
			if err != nil && !errors.Is(err, errDamagedIndex) {
				return err
			}
			defer x.close()
			if x.meta.EmbedName != "" {
				indexed, p.waits = false, true
			}
		}
		return nil
	})
	if errs.Is(err, "file_too_large") {
		err, indexed = nil, true
	}
	if err == nil {
		// After the name changed the rest of this pass would build what the next one throws away.
		defer func() { w.seen = nil }()
		for w.Embed.Set() == p.name && ctx.Err() == nil {
			var step step
			step, err = w.collectionsTurn(ctx, id, p)
			if err != nil || step.held != "" {
				if step.held != "" {
					p.held = step.held
				}
				return false, 0, "", w.after(ctx, owner, p, err)
			}
			p.worked = p.worked || !step.done && step.held == ""
			if step.done {
				return indexed, step.failed, "", nil
			}
		}
		return false, 0, "", nil
	}
	return false, 0, "", w.after(ctx, owner, p, err)
}

func errChangedIf(more bool) error {
	if more {
		return errChanged
	}
	return nil
}

// after says what an error of a space means: it failed for good, or it waits. Only an error of the tables or the cache
// ends the pass.
func (w *Worker) after(ctx context.Context, owner string, p *pass, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, errStale):
		return err
	case err == nil, errors.Is(err, errBusy), errors.Is(err, errChanged):
		return nil
	}
	if r := permanent(err); r != "" {
		logx.Event(ctx, "muninn.index.space_failed", logx.ID(owner), logx.ErrorKind(kind(err)))
		return w.give(ctx, owner, p, r)
	}
	if unavailable(err) {
		p.held = heldStore
	}
	w.leave(reindexWait(owner), 0)
	if !unavailable(err) {
		// What fails again and again for a reason that nothing here knows does not hold up the order for ever.
		if w.tries == nil {
			w.tries = map[string]int{}
		}
		if w.tries[owner]++; w.tries[owner] >= mostTries {
			delete(w.tries, owner)
			return w.give(ctx, owner, p, "other")
		}
	}
	logx.Event(ctx, "muninn.index.space_failed", logx.ID(owner), logx.ErrorKind(kind(err)))
	return nil
}

// sweep removes every generation of a space.
func (w *Worker) sweep(ctx context.Context, id space.ID) error {
	return w.turn(ctx, id, func(ctx context.Context, sp *space.Space, lease *space.Lease) error {
		for range maxRounds {
			st, err := sp.State(ctx)
			if err != nil {
				return err
			}
			all := parts(st)
			if len(all) == 0 {
				return nil
			}
			if err := w.replace(ctx, sp, lease, nil, all[:min(len(all), domain.MaxChanges)]); err != nil {
				return err
			}
		}
		return nil
	})
}

// give ends the order for a space that cannot be built, with the reason.
func (w *Worker) give(ctx context.Context, owner string, p *pass, reason string) error {
	// Nothing comes here again under this order, so what was built of the space goes now: a later deletion would not
	// reach it. A space that does not even open for that keeps it, and takes no deletion either.
	if id, err := space.NewID(w.Tenant, owner); err == nil && w.sweep(ctx, id) != nil {
		logx.Event(ctx, "muninn.index.objects_left", logx.Count(0))
	}
	for _, o := range p.running {
		if err := w.Orders.Follow(ctx, o.Kind, o.Number, owner, 0, reason, w.Clock.Now()); err != nil {
			return err
		}
	}
	return nil
}

// full marks a space whose index has stopped at its largest size, and takes the mark away when the index goes on.
func (w *Worker) full(ctx context.Context, owner string, err error) error {
	if errs.Is(err, "file_too_large") {
		return errors.Join(err, w.Cache.Set(ctx, search.FullKey(owner), "1", markLife))
	}
	if err == nil {
		return w.Cache.Del(ctx, search.FullKey(owner))
	}
	return err
}
