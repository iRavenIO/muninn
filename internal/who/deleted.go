package who

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/iRavenIO/muninn/internal/alert"
	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	// mostDeleted is how many deleted users one sweep works on.
	mostDeleted = 100
	// deletedAgain is how long the first failed try waits for the next one. It doubles up to deletedLongest.
	deletedAgain   = 30 * time.Second
	deletedLongest = time.Hour
	// deletedStuck is how long a deleted user may wait before the admin is told, and told again.
	deletedStuck = 24 * time.Hour
	stuckKey     = "muninn.users.not_removed"

	// livingFor is how long a copy remembers that a user was not deleted, mostLiving of how many users, and askWithin
	// how long a request waits for the table.
	livingFor  = 5 * time.Second
	mostLiving = 10_000
	askWithin  = time.Second
)

// DeletedUsers is the table of the users who were deleted. Every write is safe to send twice.
type DeletedUsers interface {
	// Add notes a user. One who still waits stays as they are; one who was done waits again.
	Add(ctx context.Context, user string, at time.Time) error
	// Due gives those whose next try has come.
	Due(ctx context.Context, now time.Time, limit int) ([]domain.DeletedUser, error)
	// Later notes that the try after tries others failed, and when the next is.
	Later(ctx context.Context, user string, tries int, at, next time.Time) error
	Done(ctx context.Context, user string, at time.Time) error
	// Again lets one who was done wait again, and nobody else: it never makes a row.
	Again(ctx context.Context, user string, at time.Time) error
	// Known says that the user has a row, waiting or done: the proof that the user was deleted.
	Known(ctx context.Context, user string) (bool, error)
	// Waiting is how many are not done, and since when the oldest of them waits.
	Waiting(ctx context.Context) (int, time.Time, error)
}

// UserDeleted hears that a user was deleted. The id is written down first, and only then is the message taken: Heimdall
// tells it once, and the queue gives a message up after a day. From then on SweepDeleted works on it until it is done.
// The first try is made here. It is safe to repeat, and an id is never given to another user, so an old message removes
// nothing of somebody new.
func (g *Gate) UserDeleted(ctx context.Context, m queue.Message) error {
	var data struct {
		User string `json:"user"`
	}
	if err := json.Unmarshal(m.Data, &data); err != nil || !ids.Valid(data.User, domain.UserPrefix) {
		logx.Event(ctx, "muninn.event.not_read", logx.ErrorKind("form"))
		return nil // it would never read better
	}
	if err := g.Deleted.Add(ctx, data.User, g.Clock.Now()); err != nil {
		return err
	}
	g.livingMu.Lock()
	delete(g.living, data.User)
	g.livingMu.Unlock()
	g.removeUser(ctx, domain.DeletedUser{ID: data.User})
	return nil
}

// SweepDeleted works on the deleted users whose next try has come. It is safe in every copy at once.
func (g *Gate) SweepDeleted(ctx context.Context) error {
	due, err := g.Deleted.Due(ctx, g.Clock.Now(), mostDeleted)
	if err != nil {
		return err
	}
	for _, u := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		g.removeUser(ctx, u)
	}
	n, since, err := g.Deleted.Waiting(ctx)
	if err != nil {
		return err
	}
	age := time.Duration(0)
	if n > 0 {
		age = max(0, g.Clock.Now().Sub(since))
	}
	g.deleting.Store(int64(n))
	g.deletingFor.Store(int64(age))
	if age < deletedStuck {
		g.teller().Clear(ctx, stuckKey)
	} else if g.teller().Raise(ctx, stuckKey, "critical", deletedStuck, map[string]any{"waiting": n, "hours": int(age.Hours())}) {
		logx.Event(ctx, "muninn.users.not_removed", logx.Count(n))
	}
	return nil
}

// Deleting is how many deleted users waited at the last sweep, and for how long the oldest of them.
func (g *Gate) Deleting() (int64, time.Duration) {
	return g.deleting.Load(), time.Duration(g.deletingFor.Load())
}

func (g *Gate) teller() alert.Teller {
	return alert.Teller{Cache: g.Spaces.Cache, Queue: g.Queue, Clock: g.Clock}
}

// removeUser makes one try. What fails is told and tried again later.
func (g *Gate) removeUser(ctx context.Context, u domain.DeletedUser) {
	there, err := g.recorded(ctx, u.ID)
	if err == nil && there {
		// The message alone is not believed: as long as the record is published it is not known that the user is gone.
		err = errs.New("version_conflict")
	}
	if err == nil {
		err = g.forgetUser(ctx, u.ID)
	}
	now := g.Clock.Now()
	if err == nil {
		if err = g.Deleted.Done(ctx, u.ID, now); err == nil {
			return
		}
	}
	if ctx.Err() != nil {
		return // told to stop: the row waits as it did
	}
	logx.Event(ctx, "muninn.user.not_removed", logx.ID(u.ID), logx.Attempt(u.Tries+1))
	wait := min(deletedAgain<<min(u.Tries, 10), deletedLongest)
	if err := g.Deleted.Later(ctx, u.ID, u.Tries, now, now.Add(wait)); err != nil {
		logx.Event(ctx, "muninn.user.not_removed", logx.ID(u.ID), logx.ErrorKind("store"))
	}
}

// recorded says whether Heimdall publishes the user now. It asks the cache itself: what the verifier remembers for some
// seconds does for a request, and not for whether a space may stay. A record that does not read is there too.
func (g *Gate) recorded(ctx context.Context, user string) (bool, error) {
	_, there, err := g.Spaces.Cache.Get(ctx, cache.Key("heimdall", "user", user))
	return there, err
}

// forgetUser removes the header first: whatever fails after it, the space is closed. The key goes with it, so that
// nothing in the space can be read any more. The index service removes the rest, as for a shared space.
func (g *Gate) forgetUser(ctx context.Context, user string) error {
	if err := g.removeHeader(ctx, user); err != nil {
		return err
	}
	return errors.Join(
		g.Consents.Forget(ctx, user),
		g.Spaces.Cache.Del(ctx, cache.Key("muninn", "head", user)),
		g.Spaces.Cache.Del(ctx, space.SizeKey(user)), g.Spaces.Cache.SRem(ctx, space.SizedKey, user))
}

// proved says whether a table says that the owner of a space is gone for good. A record that is missing, a suspension,
// an error or a timeout never does.
func (g *Gate) proved(ctx context.Context, owner string) (bool, error) {
	if ids.Prefix(owner) == domain.SpacePrefix {
		row, found, err := g.Table.Row(ctx, owner)
		return err == nil && found && row.Deleted, err
	}
	known, err := g.Deleted.Known(ctx, owner)
	return err == nil && known, err
}

// removeHeader closes a space for good and tells the index service to remove the rest of it. It is the one place that
// removes a header, and whoever asks for it, it asks for the proof itself.
func (g *Gate) removeHeader(ctx context.Context, owner string) error {
	id, err := space.NewID(g.Tenant, owner)
	if err != nil {
		return err
	}
	gone, err := g.proved(ctx, owner)
	if err != nil {
		return err
	}
	if !gone {
		logx.Event(ctx, "muninn.space.not_proved", logx.ID(owner))
		return notVisible()
	}
	if err := g.erase(ctx, id); err != nil {
		return err
	}
	if err := g.Queue.Publish(ctx, sharedDeleted, muninn, map[string]any{"space": owner}); err != nil {
		return errs.New("store_unavailable", map[string]any{"store": "queue"})
	}
	return nil
}

// erase deletes a header between two records of the ledger, for removeHeader alone. One that is gone already was told of when it went.
func (g *Gate) erase(ctx context.Context, id space.ID) error {
	// Proof: the owner's row in muninn_deleted_user, or deleted_at of the shared space, read by removeHeader just before.
	remove := func() error { return g.Spaces.Objects.Delete(ctx, id.Key(space.HeaderName)) }
	if g.Ledger.Teller == nil {
		return remove()
	}
	there, err := g.Spaces.Headed(ctx, id)
	if err != nil {
		return err
	}
	if !there {
		return remove()
	}
	n, err := g.Spaces.Count(ctx, id)
	if err != nil {
		return err
	}
	return g.Ledger.Erased(ctx, id.Owner(), n, remove)
}

// notDeleted asks the table, each time, whether the user was deleted. When it cannot be known the answer is an error.
func (g *Gate) notDeleted(ctx context.Context, user string) error {
	known, err := g.Deleted.Known(ctx, user)
	if err == nil && known {
		err = notVisible()
	}
	return err
}

// alive refuses a user who was deleted, before anything of the request is done. That a user has no row is remembered
// for livingFor, and that one has never. When the table does not answer, a user goes on whose record Heimdall publishes
// at this moment: it takes the record away before it deletes, and users' spaces work without a leader of rqlite.
func (g *Gate) alive(ctx context.Context, user string) error {
	now := g.Clock.Now() // before the question, so that the memory ends livingFor after it at the latest
	g.livingMu.Lock()
	until, ok := g.living[user]
	g.livingMu.Unlock()
	if ok && now.Before(until) {
		return nil
	}
	asking, stop := context.WithTimeout(ctx, askWithin)
	defer stop()
	err := g.notDeleted(asking, user)
	if errs.Is(err, "space_not_found") {
		return err
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if there, e := g.recorded(ctx, user); e != nil || !there {
			if asking.Err() != nil {
				err = errs.New("store_unavailable", map[string]any{"store": "database"})
			}
			return err
		}
	}
	g.livingMu.Lock()
	defer g.livingMu.Unlock()
	if len(g.living) >= mostLiving {
		maps.DeleteFunc(g.living, func(_ string, until time.Time) bool { return !now.Before(until) })
	}
	if g.living == nil || len(g.living) >= mostLiving {
		g.living = map[string]time.Time{}
	}
	g.living[user] = now.Add(livingFor)
	return nil
}

// stillThere is asked once a user's space was made. A user who was deleted meanwhile keeps none: the row says so, and
// is worked again, since it may have been done before this header was written. When the record alone is missing the
// making fails and removes nothing: another copy may serve the same user, and the next request goes on from here.
func (g *Gate) stillThere(ctx context.Context, user string) error {
	switch err := g.notDeleted(ctx, user); {
	case errs.Is(err, "space_not_found"):
		if e := g.Deleted.Again(ctx, user, g.Clock.Now()); e != nil {
			return e
		}
		g.removeUser(ctx, domain.DeletedUser{ID: user})
		return err
	case err != nil:
		return err
	}
	there, err := g.recorded(ctx, user)
	if err == nil && !there {
		err = notVisible()
	}
	return err
}

// notOpened is the answer for a space that has something and no header. gone says that its owner was deleted
// meanwhile: then this is how it has to be. Otherwise its key is lost, and only people can give it back: the admin is
// told, once a day as long as somebody asks, and nothing of the space is touched.
func (g *Gate) notOpened(ctx context.Context, owner string, gone bool, err error) error {
	if gone {
		return notVisible()
	}
	if g.teller().Raise(ctx, alert.NotOpened+owner, "critical", alert.Daily, map[string]any{"space": owner}) {
		logx.Event(ctx, "muninn.space.not_opened", logx.ID(owner), logx.ErrorKind("key"))
	}
	return err
}
