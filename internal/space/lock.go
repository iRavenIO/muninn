package space

import (
	"context"
	"crypto/rand"
	_ "embed"
	mrand "math/rand/v2"
	"time"

	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
)

// The lock of a space for an object store without conditional writes.
const (
	lockLife = 10 * time.Second
	// lockHold ends the holder's context long before the lock ends, so that no write of a holder lands after
	// another has the lock.
	lockHold = 5 * time.Second
	lockWait = 5 * time.Second
)

//go:embed unlock.lua
var unlockSource string

var unlock = cache.NewScript(unlockSource)

// Held is a taken lock. Its context ends after lockHold.
type Held struct {
	context.Context
	// Release gives the lock back. Keep leaves it to end by itself: a write whose answer was lost may still arrive.
	Release, Keep func()
	// Still says that the cache still has this holder's lock; an emptied cache does not.
	Still func() bool
}

// Lock takes the one lock of a space, which every copy of every service sees.
type Lock func(ctx context.Context, owner string) (Held, error)

// CacheLock is the lock muninn:commit:<space>.
type CacheLock struct {
	Cache cache.Client
	Clock clock.Clock
	// Wait pauses between two tries; nil is a real pause.
	Wait func(ctx context.Context, d time.Duration) error
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Take waits for the lock at most lockWait and then answers cache_unavailable.
func (l *CacheLock) Take(ctx context.Context, owner string) (Held, error) {
	key, value := cache.Key("muninn", "commit", owner), rand.Text()
	wait := l.Wait
	if wait == nil {
		wait = pause
	}
	for began := l.Clock.Now(); ; {
		// Counted from before the lock is asked for, so that the context ends first.
		held, cancel := context.WithTimeout(ctx, lockHold)
		ok, err := l.Cache.SetNX(held, key, value, lockLife)
		if ok && err == nil {
			return Held{
				Context: held,
				Release: func() {
					cancel()
					// A release that fails leaves the lock to its life.
					_, _ = l.Cache.Run(context.WithoutCancel(ctx), unlock, []string{key}, value)
				},
				Keep: cancel,
				Still: func() bool {
					v, found, err := l.Cache.Get(held, key)
					return err == nil && found && v == value && held.Err() == nil
				},
			}, nil
		}
		cancel()
		if err != nil {
			return Held{}, err
		}
		if l.Clock.Now().Sub(began) >= lockWait {
			return Held{}, errs.New("cache_unavailable")
		}
		if err := wait(ctx, 5*time.Millisecond+mrand.N(20*time.Millisecond)); err != nil {
			return Held{}, err
		}
	}
}
