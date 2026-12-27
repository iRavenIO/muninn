package index

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	// mostRemoved is how many objects of a deleted space one unit removes before others have their turn.
	mostRemoved = 10_000
	// removingLife is how long it is remembered that a removal was begun.
	removingLife = 30 * 24 * time.Hour
)

// remove takes away what is left of a deleted space. The message alone is not believed: a space whose owner is not
// known to be deleted, or that has its header, is not touched, and that is told.
//
// How much there was is written down before the first object goes. So the end of the removal is told with the whole
// count, also when it took several units, and when it was stopped after the last object and nothing is left to find.
func (w *Worker) remove(ctx context.Context, id space.ID, _ *space.Lease) error {
	owner := id.Owner()
	dead, err := w.Dead(ctx, owner)
	if err != nil {
		return err
	}
	found := 0
	if dead {
		if found, err = w.Spaces.Remains(ctx, id); found > 0 && err == nil {
			_, err = w.Cache.SetNX(ctx, removingKey(owner), strconv.Itoa(found), removingLife)
		}
	}
	done := false
	if dead && err == nil {
		n := 0
		n, done, err = w.Spaces.RemoveSpace(ctx, id, mostRemoved)
		w.count("objects_removed", n)
	}
	switch {
	case !dead, errors.Is(err, space.ErrSpaceThere):
		logx.Event(ctx, "muninn.index.space_is_there", logx.ID(owner))
		return errors.Join(w.Cache.Del(ctx, removingKey(owner)), w.Cache.SRem(ctx, deletedKey, owner))
	case err != nil || !done:
		return err
	}
	v, begun, err := w.Cache.Get(ctx, removingKey(owner))
	if err != nil {
		return err
	}
	if begun || found > 0 {
		if n, err := strconv.Atoi(v); err == nil {
			found = max(found, n)
		}
		w.count("spaces_removed", 1)
		logx.Event(ctx, "muninn.index.space_removed", logx.ID(owner), logx.Count(found))
	}
	// What was told of the space is over. The space leaves the set last, so that what fails here comes again.
	if err := w.agrees(ctx, owner); err != nil {
		return err
	}
	w.teller().Clear(ctx, alert.NotOpened+owner)
	if w.Orders != nil {
		if err := w.Orders.Forget(ctx, owner); err != nil {
			return err
		}
	}
	return errors.Join(w.Cache.Del(ctx, removingKey(owner)), w.Cache.Del(ctx, dailyKey(owner)), w.Cache.Del(ctx, headlessKey(owner)),
		w.Cache.SRem(ctx, waitingKey, owner), w.Cache.SRem(ctx, deletedKey, owner))
}

// headless is a space without a header that no message named. If its owner is known to be deleted, the message was lost,
// or a write that ran when the space was removed came after its end: it is removed like any deleted one, once it was
// found so for long enough. Otherwise its key is lost: nothing of it goes, as the key may be given back, and the admin
// is told.
func (w *Worker) headless(ctx context.Context, id space.ID) error {
	there, err := w.Spaces.Headed(ctx, id)
	if err != nil || there {
		return err
	}
	dead, err := w.Dead(ctx, id.Owner())
	if err != nil {
		return err
	}
	if !dead {
		if w.teller().Raise(ctx, alert.NotOpened+id.Owner(), "critical", alert.Daily, map[string]any{"space": id.Owner()}) {
			logx.Event(ctx, "muninn.space.not_opened", logx.ID(id.Owner()), logx.ErrorKind("key"))
		}
		return nil
	}
	return w.remainder(ctx, id.Owner())
}

// remainder is what a space of a dead owner without a header left: it is removed when it was found so for long enough.
func (w *Worker) remainder(ctx context.Context, owner string) error {
	old, err := w.since(ctx, headlessKey(owner), headlessFor)
	if err != nil || !old {
		return err
	}
	return w.Cache.SAdd(ctx, deletedKey, owner)
}

// departed is a space of an owner who is known to be deleted. If its header is there, because a copy died at the wrong
// moment or a backup was put back, the service `store` is asked to remove it once more; its message then brings the
// rest here. Whether the header reads and the key opens does not matter.
func (w *Worker) departed(ctx context.Context, id space.ID) error {
	there, err := w.Spaces.Headed(ctx, id)
	if err != nil {
		return err
	}
	if !there {
		return w.remainder(ctx, id.Owner())
	}
	logx.Event(ctx, "muninn.index.deleted_is_there", logx.ID(id.Owner()))
	return w.Again(ctx, id.Owner())
}

// damaged marks a space whose log and snapshot do not agree. Nothing of it is removed until they do. It is told once,
// and what else there is to do for the space is done as ever.
func (w *Worker) damaged(ctx context.Context, owner string) error {
	if w.teller().Raise(ctx, damagedAlert+owner, "critical", alert.Once, map[string]any{"space": owner}) {
		logx.Event(ctx, "muninn.index.space_damaged", logx.ID(owner))
	}
	return w.Cache.SAdd(ctx, damagedKey, owner)
}

// agrees takes the mark away.
func (w *Worker) agrees(ctx context.Context, owner string) error {
	w.teller().Clear(ctx, damagedAlert+owner)
	return w.Cache.SRem(ctx, damagedKey, owner)
}

func (w *Worker) teller() alert.Teller {
	return alert.Teller{Cache: w.Cache, Queue: w.Spaces.Queue, Clock: w.Clock}
}
