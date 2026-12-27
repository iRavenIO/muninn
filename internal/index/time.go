package index

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

//go:embed time.lua
var timeSource string

var timeScript = cache.NewScript(timeSource)

// CacheTime is the clock of the machine that the cache runs on. An answer that is no time is an error, so that nothing
// is removed by it.
func CacheTime(c cache.Client) func(context.Context) (time.Time, error) {
	return func(ctx context.Context) (time.Time, error) {
		got, err := c.Run(ctx, timeScript, []string{waitingKey})
		if err != nil {
			return time.Time{}, err
		}
		if parts, ok := got.([]any); ok && len(parts) == 2 {
			if s, err := strconv.ParseInt(fmt.Sprint(parts[0]), 10, 64); err == nil && s > 0 {
				return time.Unix(s, 0), nil
			}
		}
		return time.Time{}, errs.New("cache_unavailable")
	}
}

// ClockObject is the one object outside every space. It is empty, and is written to see the time that the store gives
// it.
const ClockObject = "clock"

// StoreTime is the clock of the object store. Another copy may write the object in between: then the time is a little
// later and still not ahead of the store's.
func StoreTime(objects space.Store) func(context.Context) (time.Time, error) {
	return func(ctx context.Context) (time.Time, error) {
		if err := objects.Put(ctx, ClockObject, bytes.NewReader(nil), 0); err != nil {
			return time.Time{}, err
		}
		page, err := objects.List(ctx, ClockObject, "")
		if err != nil {
			return time.Time{}, err
		}
		if len(page) == 0 || page[0].Key != ClockObject || page[0].Modified.Unix() <= 0 {
			return time.Time{}, errs.New("store_unavailable", map[string]any{"store": "object"})
		}
		return page[0].Modified, nil
	}
}

const (
	// clocksApart is how far two clocks may differ before somebody is told. The shortest age that something is removed
	// by is an hour.
	clocksApart = 10 * time.Minute
	// clocksEvery is how often each copy looks at the clocks, and how often it tells at most.
	clocksEvery = time.Hour
)

// clocks is what this copy found at its last look.
type clocks struct {
	mu           sync.Mutex
	looked       time.Time // by the clock of this copy; zero is never
	cache, store float64   // how many seconds they are ahead of the clock of this copy
	fine         bool      // the last look was told as that, or needed no telling
}

// now is the earlier of the clocks of this copy and of the cache. Without the other clock nothing is old.
func (w *Worker) now(ctx context.Context) (time.Time, error) {
	other, err := w.Other(ctx)
	if err != nil {
		return time.Time{}, err
	}
	return earliest(w.Clock.Now(), other), nil
}

// storeNow is the earliest of all three clocks. What is removed by its age is removed by this one: an object is as old
// as the time that the store gave it says, and with a store that is behind it would look old too early.
func (w *Worker) storeNow(ctx context.Context) (time.Time, error) {
	other, err := w.Other(ctx)
	if err != nil {
		return time.Time{}, err
	}
	store, err := w.StoreTime(ctx)
	if err != nil {
		return time.Time{}, err
	}
	mine := w.Clock.Now()
	w.compared(ctx, mine, other, store)
	return earliest(mine, other, store), nil
}

func earliest(all ...time.Time) time.Time {
	out := all[0]
	for _, t := range all[1:] {
		if t.Before(out) {
			out = t
		}
	}
	return out
}

// watchClocks looks at the clocks once an hour in every copy, also in one that never walks: a clock that is far behind
// holds back every removal by age, and nothing else would say so.
func (w *Worker) watchClocks(ctx context.Context) {
	now := w.Clock.Now()
	w.clocks.mu.Lock()
	since := now.Sub(w.clocks.looked)
	due := w.clocks.looked.IsZero() || since >= clocksEvery || since < 0
	if due {
		w.clocks.looked = now
	}
	w.clocks.mu.Unlock()
	if due {
		_, _ = w.storeNow(ctx) // a store that does not answer is told where it is needed
	}
}

// compared keeps how far the clocks are apart, and tells it when it is too much: once an hour at most, by whichever copy.
func (w *Worker) compared(ctx context.Context, mine, other, store time.Time) {
	c, s := other.Sub(mine).Seconds(), store.Sub(mine).Seconds()
	apart := max(math.Abs(c), math.Abs(s), math.Abs(c-s)) > clocksApart.Seconds()
	w.clocks.mu.Lock()
	was := w.clocks.fine
	w.clocks.cache, w.clocks.store, w.clocks.fine = c, s, !apart
	w.clocks.mu.Unlock()
	switch {
	case apart:
		if w.teller().Raise(ctx, clocksAlert, "warning", clocksEvery, map[string]any{"cache_seconds": int(c), "store_seconds": int(s)}) {
			logx.Event(ctx, "muninn.index.clocks_apart", logx.ErrorKind("clock"), logx.Count(int(max(math.Abs(c), math.Abs(s)))))
		}
	case !was:
		// Only a copy that found it so, or has just begun, says that it is over: the clock of another may still be wrong.
		w.teller().Clear(ctx, clocksAlert)
	}
}

// Clocks is how many seconds the clocks of the cache and of the object store are ahead of the clock of this copy.
func (w *Worker) Clocks() map[string]float64 {
	w.clocks.mu.Lock()
	defer w.clocks.mu.Unlock()
	return map[string]float64{"cache": w.clocks.cache, "store": w.clocks.store}
}
