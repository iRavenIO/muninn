// Package index is the work of the service `index`: off the caller's path it merges the segments of collections, writes
// snapshots, and removes what the installation no longer keeps and what is left of deleted spaces.
package index

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	// lookEvery is how often the spaces that wait are looked at. What a busy space does in between is one look.
	lookEvery = 5 * time.Second
	// walkEvery is how often one copy goes over all spaces. dailyLife is how long a space is then left alone: less than
	// a day, so that no day is left out.
	walkEvery = time.Hour
	dailyLife = 23 * time.Hour
	// leaseLife is how long a copy has a space for itself, unitFor how long it may work on it: well inside the lease.
	leaseLife = 15 * time.Minute
	unitFor   = 10 * time.Minute

	firstWait = 10 * time.Second
	longest   = time.Hour
	// closedWait is how long a space is left alone whose key does not open: nothing here can make it open.
	closedWait = 6 * time.Hour
	// The pause of all work after awayTimes units in a row found a store away.
	awayTimes    = 3
	longestPause = 5 * time.Minute
	// mostWaits bounds what is remembered of failures.
	mostWaits = 10_000
)

var (
	waitingKey = cache.Key("muninn", "index", "waiting")
	deletedKey = cache.Key("muninn", "index", "deleted")
	walkKey    = cache.Key("muninn", "index", "walk")
	damagedKey = cache.Key("muninn", "index", "damaged")
)

const (
	damagedAlert = "muninn.space.damaged."
	clocksAlert  = "muninn.index.clocks"
)

func dailyKey(owner string) string    { return cache.Key("muninn", "index", "daily", owner) }
func headlessKey(owner string) string { return cache.Key("muninn", "index", "headless", owner) }
func removingKey(owner string) string { return cache.Key("muninn", "index", "removing", owner) }

// what is counted, for the metric muninn_index_total.
var counted = []string{"merged", "rows_dropped", "snapshots", "versions_dropped", "files_purged", "objects_removed", "log_removed",
	"snapshots_removed", "spaces_removed", "s3_objects_ended", "s3_uploads_ended", "indexed", "embedded", "skipped", "failed"}

// Worker is one copy of the service. Its fields are set once, before the first use. It works on one space at a time.
type Worker struct {
	Spaces *space.Spaces
	Tenant string
	Cache  cache.Client
	Clock  clock.Clock
	// Other is the time of another machine. What is removed by its age is removed when both clocks say so.
	Other func(context.Context) (time.Time, error)
	// StoreTime is the time of the object store: the age of an object is counted from what the store wrote on it.
	StoreTime func(context.Context) (time.Time, error)
	// Dead says that it is known that the owner of a space is no more. Without that nothing is taken for deleted.
	Dead func(ctx context.Context, owner string) (bool, error)
	// Again has the service `store` remove the space of a dead owner once more: this one never removes a header.
	Again func(ctx context.Context, owner string) error
	// Ready says that the settings were read. Before that the usual values would stand for what the installation chose.
	Ready  func() bool
	Policy func() space.Policy
	// UploadsFor is how long an upload in parts may stay open in the area of the S3 door. nil leaves the areas alone.
	UploadsFor func() time.Duration
	// Bounds are those of a merged segment. Memory is the most that one merge may take.
	Bounds func() vec.Bounds
	Memory func() int64
	// Turn is taken for each look, rebuild and walk, where they share the memory of the process with other work, and
	// given back with leave. nil is no share.
	Turn func(ctx context.Context) (leave func(), err error)
	// Orders are the orders to build anew; nil is an installation where nobody orders anything. Templates are renewed by
	// such an order.
	Orders    Orders
	Templates Renewer
	// Embed makes the vectors of what is searched. nil, or one without a name, is a search by words alone.
	Embed *embed.Client

	every time.Duration // of the looks; 0 is lookEvery
	known vec.Cache     // hashes of ids, and descriptions

	one    sync.Mutex // the one space that is worked on
	mu     sync.Mutex
	waits  map[string]wait
	away   int       // units in a row that found a store away
	paused time.Time // no unit begins before

	once    sync.Once
	counts  map[string]*atomic.Int64
	waiting atomic.Int64
	broken  atomic.Int64 // spaces that are marked as damaged

	clocks clocks

	// The wait between two passes of an order that find nothing to do; only Reindex touches it.
	rest      time.Duration
	restKey   string
	restUntil time.Time
	// seen is what Reindex has read of the space it works on; only Reindex touches it.
	seen *visit
	// tries counts the failures of unknown kind of each space; only Reindex touches it.
	tries map[string]int
}

// wait is how long something that failed is left alone.
type wait struct {
	until time.Time
	next  time.Duration
}

func (w *Worker) count(what string, n int) {
	w.once.Do(func() {
		w.counts = map[string]*atomic.Int64{}
		for _, c := range counted {
			w.counts[c] = &atomic.Int64{}
		}
	})
	w.counts[what].Add(int64(n))
}

// Counts is what was done since the start.
func (w *Worker) Counts() map[string]float64 {
	w.count("merged", 0)
	out := map[string]float64{}
	for k, n := range w.counts {
		out[k] = float64(n.Load())
	}
	return out
}

// Waiting is how many spaces waited at the last look.
func (w *Worker) Waiting() float64 { return float64(w.waiting.Load()) }

// Damaged is how many spaces were marked at the last walk because their log and snapshot do not agree.
func (w *Worker) Damaged() float64 { return float64(w.broken.Load()) }

// Run works until ctx ends, and returns when nothing of it runs any more. A work that is stopped anywhere leaves
// nothing that the next one does not end.
func (w *Worker) Run(ctx context.Context) {
	every := w.every
	if every == 0 {
		every = lookEvery
	}
	var both sync.WaitGroup
	both.Go(func() { w.loop(ctx, every, w.Reindex) })
	both.Go(func() { w.loop(ctx, every, w.Look) })
	both.Go(func() { w.loop(ctx, every, w.Walk) }) // that it is one walk an hour is Walk's to say
	both.Wait()
}

func (w *Worker) loop(ctx context.Context, every time.Duration, f func(context.Context) error) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if w.Ready() {
				w.inTurn(ctx, f)
			}
		}
	}
}

func (w *Worker) inTurn(ctx context.Context, f func(context.Context) error) {
	if w.Turn != nil {
		leave, err := w.Turn(ctx)
		if err != nil {
			return
		}
		defer leave()
	}
	_ = guarded(ctx, f) // what failed was told where it failed
}

// guarded turns a panic into a failure: what it says can hold content, so it is told as nothing but that.
func guarded(ctx context.Context, f func(context.Context) error) (err error) {
	defer func() {
		if recover() != nil {
			logx.Event(ctx, "muninn.index.fault")
			err = errs.New("internal_error")
		}
	}()
	return f(ctx)
}

// heard reads which space a message is about.
func (w *Worker) heard(ctx context.Context, m queue.Message, key string) error {
	var data struct {
		Space string `json:"space"`
	}
	err := json.Unmarshal(m.Data, &data)
	if err == nil {
		_, err = space.NewID(w.Tenant, data.Space)
	}
	if err != nil {
		logx.Event(ctx, "muninn.event.not_read", logx.ErrorKind("form"))
		return nil // it would never read better
	}
	return w.Cache.SAdd(ctx, key, data.Space)
}

// Changed hears that a space has a new commit. It only remembers the space, for every copy: Look does the work.
func (w *Worker) Changed(ctx context.Context, m queue.Message) error {
	return w.heard(ctx, m, waitingKey)
}

// Deleted hears that a space was deleted.
func (w *Worker) Deleted(ctx context.Context, m queue.Message) error {
	return w.heard(ctx, m, deletedKey)
}

// unavailable says that a store did not answer: then the space is not at fault, and the next one would find the same.
func unavailable(err error) bool {
	return errs.Is(err, "store_unavailable") || errs.Is(err, "cache_unavailable") || errs.Is(err, "key_service_unavailable")
}

func (w *Worker) pausing() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Clock.Now().Before(w.paused)
}

// left says that what is named failed a short time ago and is left alone.
func (w *Worker) left(name string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	f, ok := w.waits[name]
	return ok && w.Clock.Now().Before(f.until)
}

// leave leaves it alone for a time that doubles with every failure, or for at least the time that is given.
func (w *Worker) leave(name string, least time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.Clock.Now()
	if w.waits == nil {
		w.waits = map[string]wait{}
	}
	f, ok := w.waits[name]
	if !ok && len(w.waits) >= mostWaits {
		maps.DeleteFunc(w.waits, func(_ string, f wait) bool { return !now.Before(f.until) })
		if len(w.waits) >= mostWaits {
			return
		}
	}
	f.next = min(max(2*f.next, firstWait), longest)
	f.until = now.Add(max(f.next, least))
	w.waits[name] = f
}

func (w *Worker) well(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.waits, name)
}

// answered keeps the pause of all work: longer and longer while no store answers, and over with the first that does.
func (w *Worker) answered(yes bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if yes {
		w.away = 0
		return
	}
	if w.away++; w.away >= awayTimes {
		w.paused = w.Clock.Now().Add(min(firstWait<<min(w.away-awayTimes, 10), longestPause))
	}
}

// errBusy is a space that another copy works on.
var errBusy = errors.New("index: another copy has the space")

// unit runs work on one space, alone in this copy and, by the lease, in all copies. It tells what went wrong and says
// how long the space is left alone, so that a caller only goes on with the next one.
func (w *Worker) unit(ctx context.Context, owner string, work func(context.Context, space.ID, *space.Lease) error) error {
	w.one.Lock()
	defer w.one.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	id, err := space.NewID(w.Tenant, owner)
	if err != nil {
		return err
	}
	err = func() error {
		lease, ok, err := w.Spaces.Lease(ctx, "index", owner, leaseLife)
		if err != nil {
			return err
		}
		if !ok {
			return errBusy
		}
		defer lease.Release(ctx)
		within, stop := context.WithTimeout(ctx, unitFor)
		defer stop()
		return guarded(within, func(ctx context.Context) error { return work(ctx, id, lease) })
	}()
	switch {
	case err == nil:
		w.answered(true)
		w.well(owner)
	case ctx.Err() != nil, errors.Is(err, errBusy): // told to stop, or nothing was begun: no fault
	case errors.Is(err, seal.ErrSpaceKey):
		w.answered(true)
		w.count("skipped", 1)
		w.leave(owner, closedWait)
		logx.Event(ctx, "muninn.index.space_skipped", logx.ID(owner), logx.ErrorKind("key"))
	default:
		away := unavailable(err)
		w.answered(!away)
		w.count("failed", 1)
		w.leave(owner, 0)
		logx.Event(ctx, "muninn.index.space_failed", logx.ID(owner), logx.ErrorKind(kind(err)))
	}
	return err
}

func kind(err error) logx.Word {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "time"
	case errs.Is(err, "cache_unavailable"):
		return "cache"
	case errs.Is(err, "key_service_unavailable"):
		return "key_service"
	case errs.Is(err, "store_unavailable"):
		return "store"
	}
	return "space"
}

// members gives the spaces of a set in an order of their own for each look, so that copies seldom meet.
func (w *Worker) members(ctx context.Context, key string) ([]string, error) {
	all, err := w.Cache.SMembers(ctx, key)
	if err != nil {
		w.answered(false)
		return nil, err
	}
	shuffle(all)
	return slices.DeleteFunc(all, w.left), nil
}
