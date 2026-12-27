package space

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// fault is what one request to the store meets.
type fault int

const (
	fine   fault = iota
	broken       // nothing happens and an error is answered
	lost         // it happens and an error is answered
	late         // an error is answered and it happens later (a conditional write only)
)

// memory is an object store in memory that can fail, answer late and lose an answer.
type memory struct {
	mu      sync.Mutex
	clock   *testkit.FakeClock
	objects map[string][]byte
	made    map[string]time.Time
	// meet, if set, says what a request meets. op is get, put, create, list or delete.
	meet func(op, key string) fault
	// after, if set, runs once a request is done, without the store's lock.
	after   func(op, key string)
	waiting []func() // writes that have not arrived yet
	lists   []string
	gets    []string
}

func newMemory(c *testkit.FakeClock) *memory {
	return &memory{clock: c, objects: map[string][]byte{}, made: map[string]time.Time{}}
}

func away() error { return errs.New("store_unavailable", map[string]any{"store": "object"}) }

// begin takes the lock, lets a write that was on its way arrive, and says what this request meets.
func (m *memory) begin(ctx context.Context, op, key string) (fault, error) {
	runtime.Gosched()
	if err := ctx.Err(); err != nil {
		return fine, err
	}
	m.mu.Lock()
	f := fine
	if m.meet != nil {
		f = m.meet(op, key)
	}
	if len(m.waiting) > 0 && f == fine {
		m.waiting[0]()
		m.waiting = m.waiting[1:]
	}
	return f, nil
}

func (m *memory) end(op, key string) {
	m.mu.Unlock()
	if m.after != nil {
		m.after(op, key)
	}
}

func (m *memory) set(key string, b []byte) {
	m.objects[key], m.made[key] = b, m.clock.Now()
}

func (m *memory) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	f, err := m.begin(ctx, "get", key)
	if err != nil {
		return nil, err
	}
	defer m.end("get", key)
	m.gets = append(m.gets, key)
	if f != fine {
		return nil, away()
	}
	o, ok := m.objects[key]
	if !ok {
		return nil, errs.New("not_found")
	}
	return io.NopCloser(bytes.NewReader(o)), nil
}

func (m *memory) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	b, err := io.ReadAll(r)
	if size >= 0 && int64(len(b)) > size {
		b = b[:size] // a real client sends what it was told and no more
	}
	if err != nil || (size >= 0 && int64(len(b)) != size) {
		return away()
	}
	f, err := m.begin(ctx, "put", key)
	if err != nil {
		return err
	}
	defer m.end("put", key)
	if f != broken {
		m.set(key, b)
	}
	if f != fine {
		return away()
	}
	return nil
}

func (m *memory) PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) (bool, error) {
	b, err := io.ReadAll(r)
	if err != nil || int64(len(b)) != size {
		return false, away()
	}
	f, err := m.begin(ctx, "create", key)
	if err != nil {
		return false, err
	}
	defer m.end("create", key)
	write := func() bool {
		if _, ok := m.objects[key]; ok {
			return false
		}
		m.set(key, b)
		return true
	}
	switch f {
	case fine:
		return write(), nil
	case lost:
		write()
	case late:
		m.waiting = append(m.waiting, func() { write() })
	}
	return false, away()
}

func (m *memory) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	o, err := m.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(o)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(b[offset:min(offset+length, int64(len(b)))])), nil
}

func (m *memory) Delete(ctx context.Context, key string) error {
	f, err := m.begin(ctx, "delete", key)
	if err != nil {
		return err
	}
	defer m.end("delete", key)
	if f != fine {
		return away()
	}
	delete(m.objects, key)
	return nil
}

func (m *memory) List(ctx context.Context, prefix, after string) ([]blob.Object, error) {
	f, err := m.begin(ctx, "list", prefix)
	if err != nil {
		return nil, err
	}
	defer m.end("list", prefix)
	m.lists = append(m.lists, prefix)
	if f != fine {
		return nil, away()
	}
	var out []blob.Object
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			out = append(out, blob.Object{Key: k, Size: int64(len(o)), Modified: m.made[k]})
		}
	}
	slices.SortFunc(out, func(a, b blob.Object) int { return strings.Compare(a.Key, b.Key) })
	return out[:min(len(out), listPage)], nil
}

// under lists the keys that begin with prefix, without the faults.
func (m *memory) under(prefix string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func (m *memory) settle() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.meet, m.after = nil, nil
	for _, w := range m.waiting {
		w()
	}
	m.waiting = nil
}

// scripts is the fake cache with the one script of Muninn, and it knows who holds a lock.
type scripts struct {
	*testkit.FakeCache
	mu      sync.Mutex
	holders int
}

func (s *scripts) SetNX(ctx context.Context, key, value string, life time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ok, err := s.FakeCache.SetNX(ctx, key, value, life)
	if ok {
		s.holders++
	}
	return ok, err
}

func (s *scripts) Run(ctx context.Context, _ *cache.Script, keys []string, args ...any) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holders--
	v, ok, err := s.Get(ctx, keys[0])
	if err != nil || !ok || v != args[0] {
		return int64(0), err
	}
	return int64(1), s.Del(ctx, keys[0])
}

// world is one space, and what every copy of a service shares.
type world struct {
	clock       *testkit.FakeClock
	mem         *memory
	store       Store
	cache       *scripts
	cacheFor    cache.Client
	queue       *testkit.FakeQueue
	keys        *keyService
	clk         clock.Clock
	conditional bool
	limits      Limits
	id          ID
	header      Header
}

func newWorld(t *testing.T, conditional bool) *world {
	t.Helper()
	clk := testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	mem := newMemory(clk)
	w := &world{clock: clk, clk: clk, mem: mem, store: mem, cache: &scripts{FakeCache: testkit.Cache(clk)},
		keys: &keyService{m: map[string][2]string{}}, conditional: conditional,
		limits: Limits{SpaceBytes: 1 << 30, FileBytes: 64 << 20}, id: userID(t)}
	w.cacheFor = w.cache
	w.queue = testkit.Queue(ids.New("tnt"), clk)
	var err error
	w.header, err = w.creator().Create(t.Context(), w.id)
	require.NoError(t, err)
	return w
}

func (w *world) holder() *seal.Keys {
	return seal.NewKeys(w.keys, w.clk, func() time.Duration { return 1000 * time.Hour })
}

func (w *world) lock() Lock {
	l := &CacheLock{Cache: w.cacheFor, Clock: w.clk, Wait: func(ctx context.Context, _ time.Duration) error {
		// Time passes only while nobody holds the lock: that ends a lock that was left to end by itself, and never
		// the lock of a writer that is at work.
		w.cache.mu.Lock()
		if w.cache.holders == 0 {
			w.clock.Add(lockLife + time.Second)
		}
		w.cache.mu.Unlock()
		runtime.Gosched()
		return ctx.Err()
	}}
	return func(ctx context.Context, owner string) (Held, error) {
		h, err := l.Take(ctx, owner)
		if err == nil {
			keep := h.Keep
			h.Keep = func() {
				keep()
				w.cache.mu.Lock()
				w.cache.holders--
				w.cache.mu.Unlock()
			}
		}
		return h, err
	}
}

func (w *world) creator() *Creator {
	return &Creator{Objects: w.mem, Keys: w.holder(), Clock: w.clk, Conditional: func() bool { return w.conditional }, Lock: w.lock()}
}

// copyOf is one copy of a service: it has its own keys and states.
func (w *world) copyOf() *Spaces {
	return &Spaces{Objects: w.store, Cache: w.cacheFor, Queue: w.queue, Keys: w.holder(), Clock: w.clk,
		Conditional: func() bool { return w.conditional }, Lock: w.lock(), Limits: func(bool) Limits { return w.limits },
		CacheBytes: func() int64 { return 1 << 30 }, Hold: func() time.Duration { return 1000 * time.Hour }}
}

func (w *world) space() *Space { return w.copyOf().Space(w.id, w.header) }

func (w *world) key(name string) string { return w.id.Key(name) }

func create(path, body string) Change {
	return Change{Op: domain.OpPut, Path: path, Body: strings.NewReader(body), Size: int64(len(body))}
}

func update(file string, base int, body string) Change {
	return Change{Op: domain.OpPut, FileID: file, Base: base, Body: strings.NewReader(body), Size: int64(len(body))}
}

func on(op, file string, base int) Change { return Change{Op: op, FileID: file, Base: base} }

func must(t *testing.T, sp *Space, changes ...Change) []domain.Result {
	t.Helper()
	_, r, err := sp.Commit(t.Context(), "user", changes)
	require.NoError(t, err)
	return r
}

func state(t *testing.T, sp *Space) *domain.State {
	t.Helper()
	st, err := sp.State(t.Context())
	require.NoError(t, err)
	return st
}

// content opens the bytes of a version as they are in the store.
func content(t *testing.T, sp *Space, object string) string {
	t.Helper()
	key, err := sp.key(t.Context())
	require.NoError(t, err)
	o, err := sp.s.Objects.Get(t.Context(), sp.id.Key(object))
	require.NoError(t, err)
	defer func() { _ = o.Close() }()
	b, err := io.ReadAll(seal.Decrypt(key, sp.id.Object(object), o))
	require.NoError(t, err)
	return string(b)
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// whole checks that every version the state needs is in the store and is the bytes that the commit says.
func whole(t *testing.T, sp *Space, st *domain.State) {
	t.Helper()
	for _, f := range st.Files {
		for _, v := range f.Versions {
			if !v.Removed {
				require.Equal(t, v.SHA256, sum(content(t, sp, v.Object)), v.Object)
			}
		}
	}
}

func seeded(t *testing.T) *rand.Rand {
	t.Helper()
	seed := rand.Uint64()
	if s := envSeed(); s != 0 {
		seed = s
	}
	t.Logf("MUNINN_SEED=%d", seed)
	return rand.New(rand.NewPCG(seed, 1))
}

func gzipWriter(b *bytes.Buffer) *gzip.Writer { return gzip.NewWriter(b) }
