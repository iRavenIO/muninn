package space

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/errs"
)

const (
	// snapshotEvery is how many commits come before the next snapshot.
	snapshotEvery = 200
	// quietAfter is how old a commit gets before a space that is hardly written to has a snapshot after it, and how old
	// that snapshot gets before nothing older is kept. It is what bounds how long the name of a purged file stays.
	quietAfter = 7 * 24 * time.Hour
	// logAge is how old a commit is at least when it is removed. A writer that is slow (commitWithin), or a state that
	// is held (an hour at most), may still look for the number: it must find it taken, not free.
	logAge = 2 * time.Hour
)

// Compacted is what became of the snapshots and the log of a space.
type Compacted struct {
	// Log and Snapshots are how many of them were removed.
	Log, Snapshots int
}

// SnapshotIfDue writes a snapshot when there are enough commits after the newest one, or some and it is old. now is
// compared with the times that the store gave the objects.
func (sp *Space) SnapshotIfDue(ctx context.Context, now time.Time) (bool, error) {
	snaps, err := sp.listed(ctx, "snap/", 0)
	if err != nil {
		return false, err
	}
	var newest placed
	if len(snaps) > 0 {
		newest = snaps[len(snaps)-1]
	}
	commits, err := sp.listed(ctx, "log/", newest.n)
	if err != nil || len(commits) == 0 {
		return false, err
	}
	// The age is that of the newest snapshot: were it that of the first commit after it, a space that is written to
	// once a week would keep old names for three weeks.
	since := commits[0].at
	if len(snaps) > 0 {
		since = newest.at
	}
	if len(commits) < snapshotEvery && now.Sub(since) < quietAfter {
		return false, nil
	}
	_, err = sp.WriteSnapshot(ctx)
	return err == nil, err
}

// Compact removes the snapshots and the commits that no load needs any more. Nothing reads them for the sake of an old
// version of a file: the newest snapshot names every version that is kept. But they hold the names of files that were
// purged. So:
//
//   - The two newest snapshots that read stay, with every commit after the older one: when the newest is damaged, the
//     older one and the log give the same state.
//   - When nothing was written for quietAfter since the newest snapshot, it alone stays. The commit it was made after
//     stays as well: whoever holds an older state learns from it that there is more, and nobody takes its number again.
//
// Nothing goes before the first snapshot that stays was compared with what everything before it says (else ErrDiffers).
//
// It may stop anywhere. The snapshots go before the commits, so that none is left without the commits after it.
func (sp *Space) Compact(ctx context.Context, now time.Time) (Compacted, error) {
	var done Compacted
	snaps, err := sp.listed(ctx, "snap/", 0)
	if err != nil || len(snaps) == 0 {
		return done, err
	}
	commits, err := sp.listed(ctx, "log/", 0)
	if err != nil || len(commits) == 0 {
		return done, err
	}
	newest, head := snaps[len(snaps)-1], commits[len(commits)-1].n
	quiet := newest.n == head && now.Sub(newest.at) >= quietAfter
	// Without this look every space would be read every day.
	if quiet && len(snaps) == 1 && len(commits) == 1 ||
		!quiet && len(snaps) <= 2 && (len(snaps) == 1 || commits[0].n > snaps[0].n) {
		return done, nil
	}
	key, err := sp.key(ctx)
	if err != nil {
		return done, err
	}
	defer clear(key)

	type read struct {
		n     uint64
		state *domain.State
	}
	var good []read
	for i := len(snaps) - 1; i >= 0 && len(good) < 2; i-- {
		st, err := sp.readSnapshot(ctx, key, snaps[i].n)
		switch {
		case err == nil:
			good = append(good, read{snaps[i].n, st})
		case errors.Is(err, domain.ErrNewerForm):
			// A newer release wrote it, and knows better what it needs.
			return done, nil
		case errors.Is(err, seal.ErrCorrupt), errors.Is(err, domain.ErrBadObject):
		default:
			return done, err
		}
	}
	if len(good) == 0 || good[0].n != newest.n {
		if newest.n == head {
			_, err = sp.WriteSnapshot(ctx) // over the damaged one
		}
		return done, err
	}

	// Snapshots before first go, and commits up to upTo.
	var first read
	var upTo uint64
	switch {
	case quiet:
		first, upTo = good[0], head-1
	case len(good) == 2:
		first, upTo = good[1], good[1].n
	default:
		return done, nil
	}
	before := first.n
	if err := sp.compare(ctx, key, snaps, commits[0].n, first.state); err != nil {
		return done, err
	}
	for _, s := range snaps {
		if s.n < before {
			// Proof: compare found all it says in the snapshot that stays, which was read just now.
			if err := sp.s.Objects.Delete(ctx, sp.id.Key(SnapName(s.n))); err != nil {
				return done, err
			}
			done.Snapshots++
		}
	}
	for _, c := range commits {
		// In their order: what is left of the log has no holes.
		if c.n > upTo || now.Sub(c.at) < logAge {
			break
		}
		// Proof: the snapshot that stays holds what the commit did, and the commit is old by three clocks.
		if err := sp.s.Objects.Delete(ctx, sp.id.Key(LogName(c.n))); err != nil {
			return done, err
		}
		done.Log++
	}
	return done, nil
}

// ErrDiffers is a snapshot that the log does not confirm: they say different things, or the log cannot be followed. It
// is a fault of a program or of the store. Nothing is removed, so that either can still be read, and nothing is
// repaired: which of them is right is for people to say.
var ErrDiffers = errors.New("space: a snapshot and the log do not agree")

type differs struct{}

func (differs) Error() string        { return ErrDiffers.Error() }
func (differs) Is(target error) bool { return target == ErrDiffers }
func (differs) Unwrap() error        { return errs.New("internal_error") }

// compare says whether kept, the first snapshot that stays, is what everything before it leads to: the commits from 1
// on, or, where a removal has taken those away, the oldest snapshot and the commits after it. That one was compared
// when it became the first.
//
// A removal that was stopped is known by what is in the store: it takes the old snapshots first, then the commits from
// the first on, and begins only after this comparison. So where the first commits are gone and no older snapshot is
// there, kept was compared. The rest of the log then has to be there and to read, and says no more than that.
func (sp *Space) compare(ctx context.Context, key []byte, snaps []placed, begins uint64, kept *domain.State) error {
	if begins > 1 && begins >= kept.Head {
		return nil // no commit before it is left, so nothing goes that could say more
	}
	if begins > 1 && !slices.ContainsFunc(snaps, func(s placed) bool { return s.n < kept.Head }) {
		for n := begins; n <= kept.Head; n++ {
			if _, err := sp.readCommit(ctx, key, n); errs.Is(err, "not_found") || damagedObject(err) {
				return differs{}
			} else if err != nil {
				return err
			}
		}
		return nil
	}
	replay, err := sp.replay(ctx, key, snaps, begins, kept.Head)
	switch {
	case err == nil:
	case errors.Is(err, ErrLog), damagedObject(err):
		return differs{}
	default:
		return err
	}
	x, err := encodeSnapshot(kept)
	if err != nil {
		return err
	}
	y, err := encodeSnapshot(replay)
	if err != nil {
		return err
	}
	if !bytes.Equal(x, y) {
		return differs{}
	}
	return nil
}

func damagedObject(err error) bool {
	return errors.Is(err, seal.ErrCorrupt) || errors.Is(err, domain.ErrBadObject) || errors.Is(err, domain.ErrApply)
}

// replay builds the state at a commit from the oldest that is left. begins is the first commit of the log.
func (sp *Space) replay(ctx context.Context, key []byte, snaps []placed, begins, to uint64) (*domain.State, error) {
	st := domain.NewState()
	if begins > 1 {
		found := false
		for _, s := range snaps {
			if s.n+1 < begins || s.n >= to {
				continue
			}
			from, err := sp.readSnapshot(ctx, key, s.n)
			if damagedObject(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			st, found = from, true
			break
		}
		if !found {
			return nil, errHole
		}
	}
	for st.Head < to {
		c, err := sp.readCommit(ctx, key, st.Head+1)
		if errs.Is(err, "not_found") {
			return nil, errHole
		}
		if err != nil {
			return nil, err
		}
		if err := st.Apply(c); err != nil {
			return nil, err
		}
	}
	return st, nil
}
