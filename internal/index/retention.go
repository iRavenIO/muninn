package index

import (
	"context"
	"errors"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/logx"
)

// mostUnits is how often the walk goes on with one space whose merging was not done within the budget.
const mostUnits = 100

// Walk goes over every space of the installation, those without a message among them: what a lost message, a crash or
// an emptied cache left undone is done here. One copy does it, once an hour, and it does the daily work of each space
// that had none for a day. A space that fails stops no other; when no store answers, it ends, and the next one goes on
// with the spaces that are left.
func (w *Worker) Walk(ctx context.Context) error {
	if w.pausing() {
		return nil
	}
	w.watchClocks(ctx)
	first, err := w.Cache.SetNX(ctx, walkKey, "1", walkEvery)
	if err != nil {
		w.answered(false)
		return err
	}
	if !first {
		return nil
	}
	var failed error
	for place := ""; ; {
		id, next, found, err := w.Spaces.Next(ctx, w.Tenant, place)
		if err != nil {
			w.answered(false)
			return err
		}
		if !found {
			marked, err := w.Cache.SMembers(ctx, damagedKey)
			if err == nil {
				w.broken.Store(int64(len(marked)))
			}
			return errors.Join(failed, err)
		}
		place = next
		if w.pausing() || ctx.Err() != nil {
			return errors.Join(failed, ctx.Err())
		}
		owner := id.Owner()
		if w.left(owner) {
			continue
		}
		if _, done, err := w.Cache.Get(ctx, dailyKey(owner)); err != nil {
			w.answered(false)
			return err
		} else if done {
			continue
		}
		if err := w.day(ctx, owner); err != nil && !errors.Is(err, errBusy) {
			failed = err
		}
	}
}

// day is the daily work of one space, in units between which another space has its turn.
func (w *Worker) day(ctx context.Context, owner string) error {
	for n := range mostUnits {
		more := false
		if err := w.unit(ctx, owner, func(ctx context.Context, id space.ID, lease *space.Lease) (err error) {
			more, err = w.daily(ctx, id, lease, n == 0)
			return err
		}); err != nil {
			return err
		}
		if !more {
			break
		}
	}
	return w.Cache.Set(ctx, dailyKey(owner), "1", dailyLife)
}

// daily removes what is not kept any more, merges, and brings the snapshots, the log and the told size in order. The
// objects that nothing names go before the merging, so that those of a merge of today stay until tomorrow.
func (w *Worker) daily(ctx context.Context, id space.ID, lease *space.Lease, whole bool) (more bool, err error) {
	if whole {
		// First of all, with or without a header, and whether or not the space opens.
		if dead, err := w.Dead(ctx, id.Owner()); err != nil {
			return false, err
		} else if dead {
			return false, w.departed(ctx, id)
		}
	}
	sp, found, err := w.enter(ctx, id)
	if err != nil {
		return false, err
	}
	if !found {
		return false, w.headless(ctx, id)
	}
	defer sp.Forget()
	// What a lost message left out of the search index. An index that fails stops nothing else.
	index := func() (bool, error) {
		_, left, failed := w.words(ctx, sp, id, lease)
		failed = w.full(ctx, id.Owner(), failed)
		if ctx.Err() != nil || unavailable(failed) {
			return false, failed
		}
		more, err := w.merge(ctx, sp, id, lease, true)
		return more || left, errors.Join(err, failed)
	}
	if !whole {
		return index()
	}
	if err := w.Cache.Del(ctx, headlessKey(id.Owner())); err != nil {
		return false, err
	}
	w.teller().Clear(ctx, alert.NotOpened+id.Owner())
	now, err := w.storeNow(ctx)
	if err != nil {
		return false, err
	}
	policy := w.Policy()
	policy.Now = now
	r, err := sp.Retain(ctx, policy)
	w.count("versions_dropped", r.Dropped)
	w.count("files_purged", r.Purged)
	w.count("objects_removed", r.Orphans)
	if n := r.Dropped + r.Purged + r.Orphans; n > 0 {
		logx.Event(ctx, "muninn.index.retained", logx.ID(id.Owner()), logx.Count(n))
	}
	if err != nil {
		return false, err
	}
	if r.Busy {
		return false, errBusy
	}
	if err := w.leftovers(ctx, sp, now); err != nil {
		return false, err
	}
	// What is wrong in the area of the S3 door stops nothing else.
	aged := w.area(ctx, sp, id, now)
	if ctx.Err() != nil || unavailable(aged) {
		return false, aged
	}
	more, failed := index()
	failed = errors.Join(aged, failed)
	if ctx.Err() != nil || unavailable(failed) {
		return false, failed
	}
	if err := w.snapshot(ctx, sp, id); err != nil {
		return false, err
	}
	c, err := sp.Compact(ctx, now)
	w.count("log_removed", c.Log)
	w.count("snapshots_removed", c.Snapshots)
	if n := c.Log + c.Snapshots; n > 0 {
		logx.Event(ctx, "muninn.index.compacted", logx.ID(id.Owner()), logx.Count(n))
		// Nothing goes that was not compared.
		err = errors.Join(err, w.agrees(ctx, id.Owner()))
	}
	if errors.Is(err, space.ErrDiffers) {
		err = w.damaged(ctx, id.Owner())
	}
	if err != nil {
		return false, err
	}
	return more, errors.Join(sp.Tell(ctx), failed)
}

// area removes what ends by its age in the area of the S3 door.
func (w *Worker) area(ctx context.Context, sp *space.Space, id space.ID, now time.Time) error {
	if w.UploadsFor == nil {
		return nil
	}
	n, err := sp.EndByAge(ctx, now, w.UploadsFor())
	w.count("s3_objects_ended", n.Objects)
	w.count("s3_uploads_ended", n.Uploads)
	if all := n.Objects + n.Uploads; all > 0 {
		logx.Event(ctx, "muninn.s3.ended", logx.ID(id.Owner()), logx.Count(all))
	}
	return err
}
