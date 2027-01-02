package space

import (
	"container/list"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/queue"
)

const (
	// maxCommit and maxSnapshot bound what is read into memory; no commit larger than maxCommit is written.
	maxCommit   = 64 << 20
	maxSnapshot = 1 << 30
	listPage    = 1000
)

// ErrLog is a log that cannot be followed: a commit is missing, or an object is where no commit can be. The space
// stops; a commit is never passed over.
var ErrLog = errors.New("space: the log of the space is broken")

type logError struct{}

func (logError) Error() string        { return ErrLog.Error() }
func (logError) Is(target error) bool { return target == ErrLog }
func (logError) Unwrap() error        { return errs.New("internal_error") }

// Store is what the state and the commits need of the object store.
type Store interface {
	Objects
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix, after string) ([]blob.Object, error)
}

// Limits are the sizes a space may reach.
type Limits struct{ SpaceBytes, FileBytes int64 }

// Spaces is what one copy of a service holds to work on spaces. Its fields are set once, before the first use.
type Spaces struct {
	Objects Store
	Cache   cache.Client
	Queue   queue.Publisher
	Keys    *seal.Keys
	Clock   clock.Clock
	// Conditional is the setting odin.resource.object_store.conditional_writes. Lock is needed when it is false.
	Conditional func() bool
	Lock        Lock
	Limits      func(shared bool) Limits
	// Areas and AreaBytes are for the S3 door alone. AreaBytes is muninn.s3.max_mb in bytes.
	Areas     AreaStore
	AreaBytes func() int64
	// CacheBytes is muninn.state.cache_mb in bytes, Hold muninn.keys.hold_seconds.
	CacheBytes func() int64
	Hold       func() time.Duration

	mu    sync.Mutex
	byKey map[string]*list.Element
	order *list.List // of *cached, the least recently used in front
	bytes int64
}

type cached struct {
	name  string
	state *domain.State // never changed
	size  int64
	at    time.Time
}

// Space is one space, opened with its header.
type Space struct {
	s      *Spaces
	id     ID
	sealed string
}

// Space names the space whose header was read.
func (s *Spaces) Space(id ID, h Header) *Space { return &Space{s, id, h.KeySealed} }

// name includes the sealed key: a space that was made anew has nothing of the old one.
func (sp *Space) name() string { return sp.id.Prefix() + "\x00" + sp.sealed }

func (sp *Space) key(ctx context.Context) ([]byte, error) {
	return sp.s.Keys.Open(ctx, sp.id.Prefix(), sp.sealed)
}

// Held is the state that this copy has of the space, as old as it may be, or nil.
func (sp *Space) Held() *domain.State { return sp.held() }

// State gives the space's state, brought up to date. The caller does not change it.
func (sp *Space) State(ctx context.Context) (*domain.State, error) {
	key, err := sp.key(ctx)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	st := sp.held()
	if st == nil {
		return sp.reload(ctx, key)
	}
	// The hint never decides what is new. When it agrees with what is held, one look at the next number answers
	// instead of a listing; an old hint then costs a listing and nothing else.
	if v, ok, err := sp.s.Cache.Get(ctx, cache.Key("muninn", "head", sp.id.owner)); err == nil && ok &&
		v == strconv.FormatUint(st.Head, 10) {
		c, err := sp.readCommit(ctx, key, st.Head+1)
		if errs.Is(err, "not_found") {
			return st, nil
		}
		if err != nil {
			return nil, err
		}
		next := st.Clone()
		if next.Apply(c) != nil {
			// What is held may be what is wrong: the store decides.
			return sp.reload(ctx, key)
		}
		st = next
	}
	return sp.refresh(ctx, key, st)
}

// refresh applies the commits after the state's head, found by listing.
func (sp *Space) refresh(ctx context.Context, key []byte, st *domain.State) (*domain.State, error) {
	next, err := sp.follow(ctx, key, st)
	if (errors.Is(err, ErrLog) || errors.Is(err, domain.ErrApply)) && st.Head > 0 || errors.Is(err, errHole) {
		// The old commits may have been removed behind a newer snapshot, or what is held is not what the log says.
		return sp.reload(ctx, key)
	}
	if err != nil {
		return nil, err
	}
	sp.hold(next)
	return next, nil
}

func (sp *Space) reload(ctx context.Context, key []byte) (*domain.State, error) {
	st, err := sp.load(ctx, key)
	if err != nil {
		return nil, err
	}
	sp.forget()
	sp.hold(st)
	return st, nil
}

// loads is how often a load begins again because what it had listed was removed behind a newer snapshot.
const loads = 3

// load builds the state from the newest snapshot that reads and the commits after it, or from the log alone.
func (sp *Space) load(ctx context.Context, key []byte) (*domain.State, error) {
	for range loads {
		st, again, err := sp.loadOnce(ctx, key)
		if !again {
			return st, err
		}
	}
	return nil, errs.New("store_unavailable", map[string]any{"reason": "busy"})
}

// loadOnce also says whether it failed only because the space went on meanwhile.
func (sp *Space) loadOnce(ctx context.Context, key []byte) (st *domain.State, again bool, err error) {
	snaps, err := sp.numbers(ctx, "snap/", 0)
	if err != nil {
		return nil, false, err
	}
	st = domain.NewState()
	newest, gone := uint64(0), false
	if len(snaps) > 0 {
		newest = snaps[len(snaps)-1]
	}
	for i := len(snaps) - 1; i >= 0; i-- {
		found, err := sp.readSnapshot(ctx, key, snaps[i])
		if err == nil {
			st = found
			break
		}
		// Only what is wrong with the snapshot itself passes it over; a store that does not answer does not.
		missing := errs.Is(err, "not_found")
		if !errors.Is(err, seal.ErrCorrupt) && !errors.Is(err, domain.ErrBadObject) &&
			!errors.Is(err, domain.ErrNewerForm) && !missing {
			return nil, false, err
		}
		gone = gone || missing
		logx.Event(ctx, "muninn.snapshot.passed_over", logx.ID(sp.id.owner), logx.Count(int(snaps[i])))
	}
	st, err = sp.follow(ctx, key, st)
	if errors.Is(err, errHole) {
		if !gone {
			now, err := sp.numbers(ctx, "snap/", newest)
			if err != nil {
				return nil, false, err
			}
			gone = len(now) > 0
		}
		if gone {
			return nil, true, nil
		}
		return nil, false, sp.broken(ctx, err)
	}
	if err != nil {
		return nil, false, err
	}
	// A snapshot was made after its commit, so a log that ends before it has lost commits.
	if st.Head < newest {
		return nil, false, sp.broken(ctx, logError{})
	}
	return st, false, nil
}

// errHole is a commit that has to be there and is not: it was lost, or it was removed behind a newer snapshot.
var errHole error = holeError{}

type holeError struct{ logError }

// follow gives st with every commit after its head applied; st itself when there is none.
func (sp *Space) follow(ctx context.Context, key []byte, st *domain.State) (*domain.State, error) {
	numbers, err := sp.numbers(ctx, "log/", st.Head)
	if err != nil || len(numbers) == 0 {
		return st, err
	}
	next := st.Clone()
	for _, n := range numbers {
		// A number that the listing left out is asked for by name, and it has to be there.
		for next.Head < n {
			c, err := sp.readCommit(ctx, key, next.Head+1)
			if errs.Is(err, "not_found") {
				return nil, errHole
			}
			if err != nil {
				return nil, err
			}
			if err := next.Apply(c); err != nil {
				return nil, sp.broken(ctx, err)
			}
		}
	}
	return next, nil
}

func (sp *Space) broken(ctx context.Context, err error) error {
	logx.Event(ctx, "muninn.object.corrupt", logx.ID(sp.id.owner))
	return err
}

// numbers lists the numbers under log/ or snap/ that are above after, ascending.
func (sp *Space) numbers(ctx context.Context, dir string, after uint64) ([]uint64, error) {
	all, err := sp.listed(ctx, dir, after)
	if err != nil {
		return nil, err
	}
	out := make([]uint64, len(all))
	for i, o := range all {
		out[i] = o.n
	}
	return out, nil
}

// placed is a commit or a snapshot as a listing has it: its number, and when the store got it.
type placed struct {
	n  uint64
	at time.Time
}

func (sp *Space) listed(ctx context.Context, dir string, after uint64) ([]placed, error) {
	prefix := sp.id.Key(dir)
	from := ""
	if after > 0 {
		from = sp.id.Key(numbered(dir, after))
	}
	var out []placed
	for {
		page, err := sp.s.Objects.List(ctx, prefix, from)
		if err != nil {
			return nil, err
		}
		for _, o := range page {
			digits := strings.TrimPrefix(o.Key, prefix)
			n, err := strconv.ParseUint(digits, 10, 64)
			if err != nil || n == 0 || numbered(dir, n) != dir+digits {
				return nil, sp.broken(ctx, logError{})
			}
			out, from = append(out, placed{n, o.Modified}), o.Key
		}
		if len(page) < listPage {
			return out, nil
		}
	}
}

func numbered(dir string, n uint64) string {
	if dir == "snap/" {
		return SnapName(n)
	}
	return LogName(n)
}

// readObject opens an object whole. Only the object itself can be corrupt: a store that fails is told as that.
func (sp *Space) readObject(ctx context.Context, key []byte, name string, limit int64) ([]byte, error) {
	o, err := sp.s.Objects.Get(ctx, sp.id.Key(name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = o.Close() }()
	b, err := io.ReadAll(io.LimitReader(seal.Decrypt(key, sp.id.Object(name), o), limit+1))
	switch {
	case errors.Is(err, seal.ErrSource):
		return nil, errs.New("store_unavailable", map[string]any{"store": "object"})
	case err != nil:
		return nil, sp.broken(ctx, err)
	case int64(len(b)) > limit:
		return nil, sp.broken(ctx, logError{})
	}
	return b, nil
}

func (sp *Space) readCommit(ctx context.Context, key []byte, n uint64) (domain.Commit, error) {
	b, err := sp.readObject(ctx, key, LogName(n), maxCommit)
	if err != nil {
		return domain.Commit{}, err
	}
	c, err := domain.DecodeCommit(b, n)
	if err != nil {
		return c, sp.broken(ctx, err)
	}
	return c, nil
}

// Commits gives the commits after after up to to, which is not past the head. One that is gone behind a snapshot
// (the old ones are removed there) is told as changes_gone, and never left out.
func (sp *Space) Commits(ctx context.Context, after, to, head uint64) ([]domain.Commit, error) {
	key, err := sp.key(ctx)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	var out []domain.Commit
	for n := after + 1; n <= to; n++ {
		c, err := sp.readCommit(ctx, key, n)
		if errs.Is(err, "not_found") {
			snaps, err := sp.numbers(ctx, "snap/", 0)
			if err != nil {
				return nil, err
			}
			if len(snaps) == 0 || snaps[len(snaps)-1] < n {
				return nil, sp.broken(ctx, logError{})
			}
			return nil, domain.Gone(head)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// Hint is the newest commit's number as the cache has it, if it has one. It paces who waits and proves nothing.
func (sp *Space) Hint(ctx context.Context) (uint64, bool) {
	v, ok, err := sp.s.Cache.Get(ctx, cache.Key("muninn", "head", sp.id.owner))
	if err != nil || !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	return n, err == nil
}

// held gives the state this copy keeps of the space, or nil.
func (sp *Space) held() *domain.State {
	s := sp.s
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byKey[sp.name()]
	if !ok {
		return nil
	}
	h := e.Value.(*cached)
	if s.Clock.Now().Sub(h.at) >= s.Hold() {
		s.drop(e)
		return nil
	}
	s.order.MoveToBack(e)
	return h.state
}

// hold keeps a state unless a newer one is held. The hold time counts from the loading, as a key's does from its
// opening.
func (sp *Space) hold(st *domain.State) {
	size := weight(st)
	s := sp.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byKey == nil {
		s.byKey, s.order = map[string]*list.Element{}, list.New()
	}
	at := s.Clock.Now()
	if e, ok := s.byKey[sp.name()]; ok {
		h := e.Value.(*cached)
		if h.state.Head >= st.Head {
			return
		}
		at = h.at
		s.drop(e)
	}
	s.byKey[sp.name()] = s.order.PushBack(&cached{sp.name(), st, size, at})
	s.bytes += size
	for s.bytes > s.CacheBytes() && s.order.Len() > 0 {
		s.drop(s.order.Front())
	}
}

func (sp *Space) forget() {
	sp.s.mu.Lock()
	defer sp.s.mu.Unlock()
	if e, ok := sp.s.byKey[sp.name()]; ok {
		sp.s.drop(e)
	}
}

// Held is how many states are held, and about how many bytes they take.
func (s *Spaces) Held() (states int, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byKey), s.bytes
}

// Forget drops what this copy holds of the space: its state and its key. Who works on every space, one after the
// other, calls it when the work on one is done.
func (sp *Space) Forget() {
	sp.forget()
	sp.s.Keys.Forget(sp.id.Prefix())
}

// Sweep drops the states whose hold has ended.
func (s *Spaces) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.order == nil {
		return
	}
	for e := s.order.Front(); e != nil; {
		next := e.Next()
		if s.Clock.Now().Sub(e.Value.(*cached).at) >= s.Hold() {
			s.drop(e)
		}
		e = next
	}
}

// drop forgets one state. The lock is held.
func (s *Spaces) drop(e *list.Element) {
	h := s.order.Remove(e).(*cached)
	delete(s.byKey, h.name)
	s.bytes -= h.size
}

// weight is about what a state takes in memory.
func weight(st *domain.State) int64 {
	n := int64(1024)
	for _, f := range st.Files {
		// The indexes of names and references are in the sum: 200 a file and 200 a reference.
		n += 600 + int64(2*len(f.Path)) + int64(len(f.Versions))*250 + int64(len(f.Tags)+len(f.Front))*60
		for _, r := range f.Refs {
			n += 200 + int64(len(r.To)+len(r.Name)+len(r.Heading))
		}
		for _, t := range f.Tags {
			n += int64(len(t))
		}
		for k, v := range f.Front {
			n += int64(len(k) + len(v))
		}
	}
	for _, d := range st.Done {
		n += 300 + int64(len(d.Results))*50
	}
	return n
}
