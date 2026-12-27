package index

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// headlessFor is how long a space that nobody said was deleted has to be without its header before it is taken for a
// deleted one, by two looks at least that far apart.
const headlessFor = 24 * time.Hour

func shuffle(all []string) {
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
}

// Look works on the spaces that were deleted, and on those that have new commits. A space leaves its set when the work
// is done, so what was stopped or failed waits for the next look of any copy.
func (w *Worker) Look(ctx context.Context) error {
	if w.pausing() {
		return nil
	}
	if err := w.notes(ctx); err != nil {
		return err
	}
	return w.vectorless(ctx)
}

// notes takes what was deleted out of the indexes, and follows the spaces that have something new.
func (w *Worker) notes(ctx context.Context) error {
	deleted, err := w.members(ctx, deletedKey)
	if err != nil {
		return err
	}
	for _, owner := range deleted {
		if w.pausing() || ctx.Err() != nil {
			return ctx.Err()
		}
		_ = w.unit(ctx, owner, w.remove)
	}
	if err := w.late(ctx, waitingKey, behindKey, behindAfter, behindAlert); err != nil {
		w.answered(false)
		return err
	}
	waiting, err := w.members(ctx, waitingKey)
	if err != nil {
		return err
	}
	w.waiting.Store(int64(len(waiting)))
	for _, owner := range waiting {
		if w.pausing() || ctx.Err() != nil {
			return ctx.Err()
		}
		var seen uint64
		more := false
		err := w.unit(ctx, owner, func(ctx context.Context, id space.ID, lease *space.Lease) (err error) {
			seen, more, err = w.follow(ctx, id, lease)
			return w.full(ctx, owner, err)
		})
		// One whose key does not open is found again by the walk. All else that failed stays in the set.
		if err != nil && !errors.Is(err, seal.ErrSpaceKey) || more {
			continue
		}
		if err := w.done(ctx, owner, seen); err != nil {
			return err
		}
	}
	return nil
}

// done takes a space out of the set, and puts it back when it has a commit that the work did not see: its message may
// have come before the space was taken out.
func (w *Worker) done(ctx context.Context, owner string, seen uint64) error {
	if err := errors.Join(w.Cache.SRem(ctx, waitingKey, owner), w.Cache.Del(ctx, behindKey(owner))); err != nil {
		return err
	}
	v, ok, err := w.Cache.Get(ctx, headKey(owner))
	if err != nil {
		return errors.Join(err, w.Cache.SAdd(ctx, waitingKey, owner))
	}
	if head, err := strconv.ParseUint(v, 10, 64); seen > 0 && ok && err == nil && head > seen {
		return w.Cache.SAdd(ctx, waitingKey, owner)
	}
	return nil
}

// enter opens a space for one unit of work. found is false when it has no header.
func (w *Worker) enter(ctx context.Context, id space.ID) (sp *space.Space, found bool, err error) {
	h, err := space.ReadHeader(ctx, w.Spaces.Objects, id)
	if errs.Is(err, "not_found") {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return w.Spaces.Space(id, h), true, nil
}

// follow does for a space what its new commits ask for: a snapshot, the search index, and merging where there are many
// small segments. An index that cannot be brought up stops no merging.
func (w *Worker) follow(ctx context.Context, id space.ID, lease *space.Lease) (seen uint64, more bool, err error) {
	sp, found, err := w.enter(ctx, id)
	if err != nil || !found {
		return 0, false, err // it was deleted: that has a message of its own
	}
	// Its key and its state are held as long as the work goes on, and no longer.
	defer sp.Forget()
	if _, err := sp.State(ctx); err != nil {
		return 0, false, err
	}
	if err := w.snapshot(ctx, sp, id); err != nil {
		return 0, false, err
	}
	seen, left, failed := w.words(ctx, sp, id, lease)
	if ctx.Err() != nil || unavailable(failed) {
		return 0, false, failed
	}
	more, err = w.merge(ctx, sp, id, lease, false)
	return seen, more || left, errors.Join(err, failed)
}

func (w *Worker) snapshot(ctx context.Context, sp *space.Space, id space.ID) error {
	now, err := w.now(ctx)
	if err != nil {
		return err
	}
	wrote, err := sp.SnapshotIfDue(ctx, now)
	if wrote {
		w.count("snapshots", 1)
		logx.Event(ctx, "muninn.index.snapshot", logx.ID(id.Owner()))
	}
	return err
}
