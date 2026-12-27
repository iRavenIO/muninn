package space

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
)

const (
	// retainLife is how long a pass holds its lock, retainFor how long it may run: well inside the lock.
	retainLife = 15 * time.Minute
	retainFor  = 10 * time.Minute
)

// Policy is how long a space keeps what was replaced or deleted.
type Policy struct {
	KeepFor   time.Duration
	KeepCount int
	TrashFor  time.Duration
	// Now is the time that the ages are taken from. The zero value is the clock of the copy.
	Now time.Time
}

// Retained is what one pass removed: versions, files, and objects that nothing named any more. Busy says that another
// copy has the space, and nothing was done.
type Retained struct {
	Dropped, Purged int
	Orphans         int
	Busy            bool
}

// Retain removes the versions and the files that the policy no longer keeps: first the commit that no longer names
// them, then the objects. It may stop anywhere: what it leaves is named and there, or unnamed and removed later.
// One copy at a time works on a space; two would only get in each other's way.
func (sp *Space) Retain(ctx context.Context, p Policy) (Retained, error) {
	lease, ok, err := sp.s.Lease(ctx, "retain", sp.id.owner, retainLife)
	if err != nil {
		return Retained{}, err
	}
	if !ok {
		return Retained{Busy: true}, nil
	}
	defer lease.Release(ctx)
	ctx, cancel := context.WithTimeout(ctx, retainFor)
	defer cancel()
	if p.Now.IsZero() {
		p.Now = sp.s.Clock.Now()
	}

	var done Retained
	for {
		st, err := sp.State(ctx)
		if err != nil {
			return done, err
		}
		changes, dropped, purged, files := sp.removals(st, p)
		if len(changes) == 0 {
			break
		}
		if _, _, err := sp.Commit(ctx, muninnAuthor, changes); err != nil {
			return done, err
		}
		done.Dropped, done.Purged = done.Dropped+dropped, done.Purged+purged
		// What was dropped goes now; what was purged with every object of its file.
		next, err := sp.State(ctx)
		if err != nil {
			return done, err
		}
		named := next.Objects()
		for _, c := range changes {
			for _, v := range st.Files[c.FileID].Versions {
				if slices.Contains(c.Versions, v.N) && !named[v.Object] {
					// Proof: a commit of this pass dropped the version, and the state after it names the object nowhere.
					if err := sp.s.Objects.Delete(ctx, sp.id.Key(v.Object)); err != nil {
						return done, err
					}
				}
			}
		}
		if err := sp.RemoveFiles(ctx, files); err != nil {
			return done, err
		}
	}
	// What an earlier pass or a write left behind.
	done.Orphans, err = sp.removeOrphans(ctx, p.Now)
	return done, err
}

// sure gives the time that a commit was surely not made before: its own, or that of a commit before it when that is
// later, for the clock of its writer may have been behind. A time after now says nothing of the commits after it.
func sure(st *domain.State, now time.Time) func(commit uint64, at time.Time) time.Time {
	type mark struct {
		commit uint64
		at     time.Time
	}
	var all []mark
	add := func(commit uint64, at time.Time) {
		if !at.After(now) {
			all = append(all, mark{commit, at})
		}
	}
	for _, f := range st.Files {
		for _, v := range f.Versions {
			add(v.Commit, v.At)
		}
		if f.DeletedAt != nil {
			add(f.Touched, *f.DeletedAt)
		}
	}
	slices.SortFunc(all, func(a, b mark) int { return cmp.Compare(a.commit, b.commit) })
	for i := 1; i < len(all); i++ {
		if all[i-1].at.After(all[i].at) {
			all[i].at = all[i-1].at
		}
	}
	return func(commit uint64, at time.Time) time.Time {
		i, _ := slices.BinarySearchFunc(all, commit+1, func(m mark, c uint64) int { return cmp.Compare(m.commit, c) })
		if i > 0 && all[i-1].at.After(at) {
			return all[i-1].at
		}
		return at
	}
}

// removals gives the changes of the next commit of a pass: at most as many as a commit holds.
func (sp *Space) removals(st *domain.State, p Policy) (changes []Change, dropped, purged int, files []string) {
	now, since := p.Now, sure(st, p.Now)
	for _, id := range slices.Sorted(maps.Keys(st.Files)) {
		if len(changes) == domain.MaxChanges {
			return
		}
		f := st.Files[id]
		if f.DeletedAt != nil && now.Sub(since(f.Touched, *f.DeletedAt)) >= p.TrashFor {
			// Decided from this state: a file that was restored meanwhile is a conflict and stays.
			changes = append(changes, Change{Op: domain.OpPurge, FileID: id, Base: f.Newest(), Seen: st.Head})
			files = append(files, id)
			purged++
			continue
		}
		var old []int
		kept := 0
		for i := len(f.Versions) - 1; i >= 0; i-- {
			v := f.Versions[i]
			if v.Removed {
				continue
			}
			kept++
			if i < len(f.Versions)-1 && kept > p.KeepCount && now.Sub(since(v.Commit, v.At)) > p.KeepFor {
				old = append(old, v.N)
			}
		}
		if len(old) > 0 {
			changes = append(changes, Change{Op: domain.OpDrop, FileID: id, Versions: old})
			dropped += len(old)
		}
	}
	return
}
