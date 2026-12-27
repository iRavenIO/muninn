package index

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/logx"
)

const (
	// budget is how many merges one look at a space makes before others have their turn, tries how often one collection
	// is begun again because it changed.
	budget = 16
	tries  = 3
	// A collection with more than one dead row in deadPart is merged the same day. The others wait deadFor from the
	// day on which a dead row was first seen, so that one deletion a day does not write a large segment anew each day,
	// and what was deleted is gone all the same.
	deadPart = 5
	deadFor  = 7 * 24 * time.Hour
	// atOnce stands for the day on which a dead row was first seen, and is so long ago that nothing waits.
	atOnce = "0"
	// markLife is how long the cache remembers that a collection had nothing dead, or since when it has.
	markLife = 30 * 24 * time.Hour
	// leftAfter is how old what is left of a removed collection is before it is removed: the removal may still run.
	leftAfter = time.Hour
	// spare is what a merge may add to a full space: a new file is made of whole pages.
	spare = 64 << 10
)

// errChanged ends a commit that was made from a state of the collection that is no longer its state, or by a copy that
// lost its lease.
var errChanged = errors.New("index: the collection changed")

func headKey(owner string) string { return cache.Key("muninn", "head", owner) }
func cleanKey(file string) string { return cache.Key("muninn", "index", "clean", file) }
func deadKey(file string) string  { return cache.Key("muninn", "index", "dead", file) }

// merge goes over the collections of a space. deep also looks for rows that nobody needs, for which the ids have to be
// read. One collection that fails is told, left alone for a while, and stops no other.
func (w *Worker) merge(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease, deep bool) (more bool, err error) {
	st, err := sp.State(ctx)
	if err != nil {
		return false, err
	}
	left := budget
	all := vec.Folders(st)
	if own := vec.FolderAt(st, domain.SearchCollection); own.Live() {
		all = append(all, own)
	}
	for _, f := range all {
		if !f.Live() || w.left(f.File.ID) {
			continue
		}
		deep := deep
		if !deep && f.Path == domain.SearchCollection {
			// The vector of a text that was forgotten goes at once.
			v, _, err := w.Cache.Get(ctx, deadKey(f.File.ID))
			if err != nil {
				return false, err
			}
			deep = v == atOnce
		}
		if !deep && !crowded(f, w.Bounds()) {
			continue
		}
		if left == 0 {
			return true, nil
		}
		err := w.collection(ctx, sp, id, lease, f.Path, deep, &left)
		switch {
		case err == nil:
			w.well(f.File.ID)
		case errors.Is(err, errSkipped):
		case ctx.Err() != nil || unavailable(err):
			return false, err
		case errors.Is(err, errChanged):
			more = true
		default:
			w.count("failed", 1)
			w.leave(f.File.ID, 0)
			logx.Event(ctx, "muninn.index.collection_failed", logx.ID(f.File.ID))
		}
	}
	return more || left == 0, nil
}

func crowded(f vec.Folder, b vec.Bounds) bool { _, ok := f.Crowded(b); return ok }

// collection merges one collection until nothing is to be done or the budget is spent. Every merge takes away segments
// or rows, so it ends.
func (w *Worker) collection(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease, path string, deep bool, left *int) error {
	for failed := 0; *left > 0; {
		st, err := sp.State(ctx)
		if err != nil {
			return err
		}
		f := vec.FolderAt(st, path)
		if !f.Live() {
			return nil
		}
		set, err := w.known.Ready(ctx, id.Owner(), f, func(ctx context.Context, v domain.Version) (io.ReadCloser, error) {
			return sp.OpenObject(ctx, v.Object)
		})
		if err != nil {
			return err
		}
		window, due := f.Crowded(w.Bounds())
		if !due && deep {
			if window, due, err = w.dead(ctx, set); err != nil {
				return err
			}
		}
		if !due {
			return nil
		}
		if max(set.LoadNeed(), set.MergeNeed(window)) > w.Memory() {
			w.count("skipped", 1)
			w.leave(f.File.ID, closedWait)
			logx.Event(ctx, "muninn.index.merge_too_large", logx.ID(f.File.ID))
			return errSkipped
		}
		if err := set.Load(ctx); err != nil {
			return err
		}
		*left--
		err = w.mergeOnce(ctx, sp, id, lease, set, window)
		if errors.Is(err, errChanged) {
			if failed++; failed < tries {
				continue
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// errSkipped is a collection that was counted and left alone already.
var errSkipped = errors.New("index: the merge is larger than the memory")

// mergeOnce writes one merge. Either all of it is in the space or nothing: one commit takes the old segments away and
// puts the new one.
//
// What keeps a second copy, a slow copy or a user's write from being merged away is the commit and not the lease: the
// check runs on the state that the commit follows, whose number only one writer can write. It asks for exactly the
// files that were merged. The lease is asked too, so that a copy that lost it stops early.
//
// The objects of the old segments stay until the next daily work, as a query that began before still reads them. One
// that finds them gone begins again with the new.
func (w *Worker) mergeOnce(ctx context.Context, sp *space.Space, id space.ID, lease *space.Lease, set *vec.Set, window vec.Window) error {
	m, err := set.Merge(ctx, window)
	if err != nil {
		return err
	}
	var changes []space.Change
	for _, f := range m.Replaced {
		changes = append(changes, space.Change{Op: domain.OpPurge, FileID: f.ID, Base: f.Newest()})
	}
	if m.File != nil {
		defer m.File.Close()
		changes = append(changes, space.Change{Op: domain.OpPut, Path: m.Path, Kind: domain.KindVectors, Body: m.File.Reader(), Size: m.File.Size()})
	}
	_, _, err = sp.Commit(ctx, space.Muninn, changes, space.InCollections, space.TakingAway(spare),
		space.While(func(st *domain.State) error {
			if now := vec.FolderAt(st, set.Folder.Path); !now.Live() || !now.Same(set.Folder) || !lease.Still(ctx) {
				return errChanged
			}
			return nil
		}))
	if err != nil {
		return err
	}
	if set.Folder.Path == domain.SearchCollection {
		// Here a query that finds them gone begins again, and what was forgotten is in them.
		ids := make([]string, len(m.Replaced))
		for i, f := range m.Replaced {
			ids[i] = f.ID
		}
		if err := sp.RemoveFiles(ctx, ids); err != nil {
			logx.Event(ctx, "muninn.index.objects_left", logx.Count(len(ids)))
		}
	}
	w.count("merged", 1)
	w.count("rows_dropped", m.Dropped)
	logx.Event(ctx, "muninn.index.merged", logx.ID(id.Owner()), logx.Count(len(m.Replaced)))
	return nil
}

// dead finds the segment to write anew because of rows that nobody needs. The cache remembers for which files there
// were none, so that a collection that nobody changes is not read again.
func (w *Worker) dead(ctx context.Context, set *vec.Set) (vec.Window, bool, error) {
	f, none := set.Folder, vec.Window{}
	sum := sha256.New()
	for _, file := range f.Files() {
		_, _ = io.WriteString(sum, file.ID+" "+strconv.Itoa(file.Newest())+"\n")
	}
	files := hex.EncodeToString(sum.Sum(nil))
	clean, dead := cleanKey(f.File.ID), deadKey(f.File.ID)
	if was, _, err := w.Cache.Get(ctx, clean); err != nil || was == files {
		return none, false, err
	}
	if set.LoadNeed() > w.Memory() {
		w.count("skipped", 1)
		w.leave(f.File.ID, closedWait)
		logx.Event(ctx, "muninn.index.merge_too_large", logx.ID(f.File.ID))
		return none, false, errSkipped
	}
	if err := set.Load(ctx); err != nil {
		return none, false, err
	}
	rows, worst := set.Dead()
	if rows == 0 {
		return none, false, errors.Join(w.Cache.Set(ctx, clean, files, markLife), w.Cache.Del(ctx, dead))
	}
	if rows*deadPart > f.Rows() {
		return worst, true, nil
	}
	old, err := w.since(ctx, dead, deadFor)
	return worst, old, err
}

// since says whether the mark is at least that old, and sets it when there is none. One from a time that has not come
// yet says nothing and is set anew.
func (w *Worker) since(ctx context.Context, key string, age time.Duration) (bool, error) {
	now, err := w.now(ctx)
	if err != nil {
		return false, err
	}
	v, ok, err := w.Cache.Get(ctx, key)
	if err != nil {
		return false, err
	}
	if ms, err := strconv.ParseInt(v, 10, 64); ok && err == nil && !time.UnixMilli(ms).After(now) {
		return now.Sub(time.UnixMilli(ms)) >= age, nil
	}
	return false, w.Cache.Set(ctx, key, strconv.FormatInt(now.UnixMilli(), 10), markLife)
}

// leftovers removes the folders of collections whose description is gone or in the trash: a removal that was stopped.
func (w *Worker) leftovers(ctx context.Context, sp *space.Space, now time.Time) error {
	for {
		st, err := sp.State(ctx)
		if err != nil {
			return err
		}
		var changes []space.Change
		var files []string
		var from vec.Folder
		for _, f := range vec.Folders(st) {
			if f.Live() || !old(f, now) {
				continue
			}
			from = f
			all := f.Files()
			if f.File != nil {
				all = append(all[1:], f.File) // the description last: until then it says whose files these are
			}
			for _, file := range all[:min(len(all), domain.MaxChanges)] {
				changes = append(changes, space.Change{Op: domain.OpPurge, FileID: file.ID, Base: file.Newest()})
				files = append(files, file.ID)
			}
			break
		}
		if len(changes) == 0 {
			return nil
		}
		_, _, err = sp.Commit(ctx, space.Muninn, changes, space.InCollections, space.While(func(st *domain.State) error {
			if now := vec.FolderAt(st, from.Path); now.Live() || !now.Same(from) {
				return errChanged
			}
			return nil
		}))
		if errors.Is(err, errChanged) {
			return nil // somebody is at it
		}
		if err != nil {
			return err
		}
		w.count("files_purged", len(files))
		if err := sp.RemoveFiles(ctx, files); err != nil {
			return err
		}
	}
}

func old(f vec.Folder, now time.Time) bool {
	for _, file := range f.Files() {
		if now.Sub(file.Versions[len(file.Versions)-1].At) < leftAfter || file.DeletedAt != nil && now.Sub(*file.DeletedAt) < leftAfter {
			return false
		}
	}
	return true
}
