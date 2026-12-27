package index

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/queue"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

const day = 24 * time.Hour

var errAway = errs.New("store_unavailable", map[string]any{"store": "object"})

// memory is an object store in memory. meet says what a request meets before it is done, after runs once it is done.
type memory struct {
	mu      sync.Mutex
	clock   *testkit.FakeClock
	objects map[string][]byte
	made    map[string]time.Time
	meet    func(op, key string) error
	after   func(op, key string)
	silent  func() bool
	asked   int
}

func (m *memory) hooks(meet func(op, key string) error, after func(op, key string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.meet, m.after = meet, after
}

// lost says of a request whether its answer does not arrive, though it was done.
func (m *memory) lost(f func() bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.silent = f
}

func (m *memory) do(ctx context.Context, op, key string, f func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	m.asked++
	meet, after := m.meet, m.after
	m.mu.Unlock()
	if meet != nil {
		if err := meet(op, key); err != nil {
			return err
		}
	}
	m.mu.Lock()
	err := f()
	if m.silent != nil && m.silent() {
		err = errAway
	}
	m.mu.Unlock()
	if after != nil {
		after(op, key)
	}
	return err
}

func (m *memory) Get(ctx context.Context, key string) (out io.ReadCloser, err error) {
	err = m.do(ctx, "get", key, func() error {
		b, ok := m.objects[key]
		if !ok {
			return errs.New("not_found")
		}
		out = io.NopCloser(bytes.NewReader(b))
		return nil
	})
	return out, err
}

func (m *memory) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return nil, errAway // the service reads objects whole
}

func (m *memory) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if size >= 0 {
		r = io.LimitReader(r, size) // a real client sends what it was told and no more
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return errAway
	}
	return m.do(ctx, "put", key, func() error { m.objects[key], m.made[key] = b, m.clock.Now(); return nil })
}

func (m *memory) PutIfAbsent(ctx context.Context, key string, r io.Reader, _ int64) (wrote bool, err error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return false, errAway
	}
	err = m.do(ctx, "create", key, func() error {
		if _, ok := m.objects[key]; !ok {
			m.objects[key], m.made[key], wrote = b, m.clock.Now(), true
		}
		return nil
	})
	return wrote, err
}

func (m *memory) Delete(ctx context.Context, key string) error {
	return m.do(ctx, "delete", key, func() error { delete(m.objects, key); return nil })
}

func (m *memory) List(ctx context.Context, prefix, after string) (out []blob.Object, err error) {
	err = m.do(ctx, "list", prefix, func() error {
		for k, b := range m.objects {
			if strings.HasPrefix(k, prefix) && k > after {
				out = append(out, blob.Object{Key: k, Size: int64(len(b)), Modified: m.made[k]})
			}
		}
		slices.SortFunc(out, func(a, b blob.Object) int { return strings.Compare(a.Key, b.Key) })
		out = out[:min(len(out), 1000)]
		return nil
	})
	return out, err
}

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

func (m *memory) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked
}

// keyService seals by remembering.
type keyService struct {
	mu     sync.Mutex
	m      map[string][2]string
	opened int
	err    error
}

func (s *keyService) Seal(_ context.Context, _ string, plain []byte, aad string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := ids.New("seal")
	s.m[out] = [2]string{string(plain), aad}
	return out, nil
}

func (s *keyService) Open(_ context.Context, _, sealed, aad string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened++
	if s.err != nil {
		return nil, s.err
	}
	if v, ok := s.m[sealed]; ok && v[1] == aad {
		return []byte(v[0]), nil
	}
	return nil, errs.New("key_service_unavailable")
}

// scripts is the fake cache with the one script that a lease runs.
type scripts struct{ *testkit.FakeCache }

func (s scripts) Run(ctx context.Context, _ *cache.Script, keys []string, args ...any) (any, error) {
	v, ok, err := s.Get(ctx, keys[0])
	if err != nil || !ok || len(args) != 1 || v != args[0] {
		return int64(0), err
	}
	return int64(1), s.Del(ctx, keys[0])
}

// world is one installation, and what every copy of its services shares.
type world struct {
	t      *testing.T
	tenant string
	clock  *testkit.FakeClock
	mem    *memory
	cache  scripts
	queue  *testkit.FakeQueue
	keys   *keyService
	policy space.Policy
	bounds vec.Bounds
	memory int64
	embed  *embed.Client
	// other is what the second clock says; nil is the clock of the world.
	other func(context.Context) (time.Time, error)
	// store is what the clock of the object store says; nil is the clock of the world.
	store func(context.Context) (time.Time, error)
	// gone are the owners of whom it is known that they were deleted, again those whose removal was asked for once more.
	gone   map[string]bool
	again  []string
	dense  bool          // add writes segments that are as small as can be
	limit  int64         // of the bytes of a space
	users  *space.Spaces // the copy that the users write with
	owner  string        // a user with a space
	orders whotest.Orders
	// fileBytes is the largest file; 0 is the usual one.
	fileBytes int64
}

func newWorld(t *testing.T) *world {
	t.Helper()
	clk := testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	w := &world{t: t, tenant: ids.New("tnt"), clock: clk, cache: scripts{testkit.Cache(clk)},
		mem:  &memory{clock: clk, objects: map[string][]byte{}, made: map[string]time.Time{}},
		keys: &keyService{m: map[string][2]string{}}, policy: space.Policy{KeepFor: 90 * day, KeepCount: 20, TrashFor: 30 * day},
		bounds: vec.Bounds{Rows: 100, Bytes: 8 << 20}, memory: 1 << 30, limit: 1 << 30, gone: map[string]bool{}}
	w.queue = testkit.Queue(w.tenant, clk)
	w.users = w.spaces()
	w.owner = w.user()
	return w
}

func (w *world) spaces() *space.Spaces {
	hold := func() time.Duration { return time.Hour }
	return &space.Spaces{Objects: w.mem, Cache: w.cache, Queue: w.queue, Keys: seal.NewKeys(w.keys, w.clock, hold), Clock: w.clock,
		Conditional: func() bool { return true }, CacheBytes: func() int64 { return 1 << 30 }, Hold: hold,
		Limits: func(bool) space.Limits {
			return space.Limits{SpaceBytes: w.limit, FileBytes: cmp.Or(w.fileBytes, 64<<20)}
		}}
}

// copyOf is one copy of the service `index`.
func (w *world) copyOf() *Worker {
	other := w.other
	if other == nil {
		other = func(context.Context) (time.Time, error) { return w.clock.Now(), nil }
	}
	store := w.store
	if store == nil {
		store = func(context.Context) (time.Time, error) { return w.clock.Now(), nil }
	}
	return &Worker{Spaces: w.spaces(), Tenant: w.tenant, Cache: w.cache, Clock: w.clock, Other: other, StoreTime: store,
		Dead:  func(_ context.Context, owner string) (bool, error) { return w.gone[owner], nil },
		Again: func(_ context.Context, owner string) error { w.again = append(w.again, owner); return nil },
		Ready: func() bool { return true }, Policy: func() space.Policy { return w.policy },
		Bounds: func() vec.Bounds { return w.bounds }, Memory: func() int64 { return w.memory }, Embed: w.embed, Orders: &w.orders}
}

func (w *world) id(owner string) space.ID {
	w.t.Helper()
	id, err := space.NewID(w.tenant, owner)
	require.NoError(w.t, err)
	return id
}

// user makes a user with a space.
func (w *world) user() string {
	w.t.Helper()
	owner := ids.New(domain.UserPrefix)
	c := &space.Creator{Objects: w.mem, Keys: seal.NewKeys(w.keys, w.clock, func() time.Duration { return time.Hour }), Clock: w.clock,
		Conditional: func() bool { return true }}
	_, err := c.Create(w.t.Context(), w.id(owner))
	require.NoError(w.t, err)
	return owner
}

func (w *world) open(s *space.Spaces, owner string) *space.Space {
	w.t.Helper()
	h, err := space.ReadHeader(context.Background(), w.mem, w.id(owner))
	require.NoError(w.t, err)
	return s.Space(w.id(owner), h)
}

func (w *world) state(owner string) *domain.State {
	w.t.Helper()
	st, err := w.open(w.spaces(), owner).State(w.t.Context())
	require.NoError(w.t, err)
	return st
}

func (w *world) commit(owner string, changes ...space.Change) []domain.Result {
	w.t.Helper()
	_, r, err := w.open(w.users, owner).Commit(context.Background(), "user", changes, space.InCollections)
	require.NoError(w.t, err)
	return r
}

func put(path string, b []byte) space.Change {
	return space.Change{Op: domain.OpPut, Path: path, Body: bytes.NewReader(b), Size: int64(len(b)), Kind: kindOf(path)}
}

func kindOf(path string) string {
	if strings.Contains(path, "/seg-") {
		return domain.KindVectors
	}
	return ""
}

// collection makes one for vectors of one number.
func (w *world) collection(owner, path string) {
	w.t.Helper()
	b, err := vec.New(1, "l2", w.clock.Now()).Encode()
	require.NoError(w.t, err)
	w.commit(owner, put(vec.DescriptionPath(path), b))
}

// dense is a segment without the index over the ids, which takes a large part when the ids are long. A merge
// of such segments writes a larger one.
func dense(items []vec.Item) (*sqlbox.File, error) {
	f := sqlbox.New()
	d, err := sqlbox.OpenFill(context.Background(), f, 8<<20)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return f, d.Fill(context.Background(), "CREATE TABLE item (id TEXT, vector BLOB, text TEXT, tags TEXT, gone INTEGER)",
		"INSERT INTO item (id, vector, text, tags, gone) VALUES (?1, ?2, 'text of ' || ?1, '{}', 0)", func(yield func([]any) bool) {
			for _, i := range items {
				if !yield([]any{i.ID, i.Vector}) {
					return
				}
			}
		})
}

// add writes one segment, as an upload does: again when the collection changed meanwhile.
func (w *world) add(owner, path string, items map[string]float32, gone ...string) {
	w.t.Helper()
	var list []vec.Item
	for _, id := range slices.Sorted(keysOf(items)) {
		v, err := sqlbox.Vector([]float32{items[id]}, 1)
		require.NoError(w.t, err)
		text := "text of " + id
		list = append(list, vec.Item{ID: id, Vector: v, Text: &text, Tags: `{"tag":"` + id + `"}`})
	}
	f, err := vec.Build(context.Background(), list, gone)
	if w.dense {
		f, err = dense(list)
	}
	require.NoError(w.t, err)
	defer f.Close()
	b, err := io.ReadAll(f.Reader())
	require.NoError(w.t, err)
	for range 20 {
		sp := w.open(w.users, owner)
		st, err := sp.State(context.Background())
		require.NoError(w.t, err)
		was := vec.FolderAt(st, path)
		_, _, err = sp.Commit(context.Background(), "user", []space.Change{put(vec.SegmentPath(path, was.Next(), len(list), len(gone)), b)},
			space.InCollections, space.While(func(st *domain.State) error {
				if !vec.FolderAt(st, path).Same(was) {
					return errAgain
				}
				return nil
			}))
		if err == errAgain {
			continue
		}
		require.NoError(w.t, err)
		return
	}
	w.t.Fatal("the collection never stands still")
}

var errAgain = fmt.Errorf("again")

func keysOf(m map[string]float32) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// set is the collection as a query sees it now.
func (w *world) set(owner, path string) *vec.Set {
	w.t.Helper()
	sp := w.open(w.spaces(), owner)
	st, err := sp.State(context.Background())
	require.NoError(w.t, err)
	set, err := (&vec.Cache{}).Ready(context.Background(), owner, vec.FolderAt(st, path),
		func(ctx context.Context, v domain.Version) (io.ReadCloser, error) {
			return sp.OpenObject(ctx, v.Object)
		})
	require.NoError(w.t, err)
	return set
}

func nearest(t *testing.T, set *vec.Set) map[string]float32 {
	t.Helper()
	zero, err := sqlbox.Vector([]float32{0}, 1)
	require.NoError(t, err)
	hits, err := set.Nearest(context.Background(), zero, 1000, nil)
	require.NoError(t, err)
	out := map[string]float32{}
	for _, h := range hits {
		require.NotContains(t, out, h.ID, "an item twice")
		require.Equal(t, "text of "+h.ID, *h.Text)
		out[h.ID] = float32(h.Distance)
	}
	return out
}

func (w *world) holds(owner, path string) map[string]float32 {
	w.t.Helper()
	return nearest(w.t, w.set(owner, path))
}

func (w *world) segments(owner, path string) int {
	w.t.Helper()
	return len(vec.FolderAt(w.state(owner), path).Segments)
}

// told gives the worker what the queue has of a subject, the oldest first.
func (w *world) told(to *Worker) {
	w.t.Helper()
	for _, m := range w.queue.Sent(changedSubject) {
		require.NoError(w.t, to.Changed(w.t.Context(), m.Message))
	}
	for _, m := range w.queue.Sent(deletedSubject) {
		require.NoError(w.t, to.Deleted(w.t.Context(), m.Message))
	}
}

const (
	changedSubject = "odin.muninn.space.changed"
	deletedSubject = "odin.muninn.space.deleted"
)

func message(t *testing.T, data any) queue.Message {
	t.Helper()
	b, err := json.Marshal(data)
	require.NoError(t, err)
	return queue.Message{Data: b}
}

// follow is one look at everything that happened until now.
func (w *world) follow(to *Worker) {
	w.t.Helper()
	w.told(to)
	require.NoError(w.t, to.Look(w.t.Context()))
}

// days lets time pass, with a walk each day.
func (w *world) days(to *Worker, n int) {
	w.t.Helper()
	for range n {
		w.clock.Add(day + time.Minute)
		require.NoError(w.t, to.Walk(w.t.Context()))
	}
}

// plain is every object of the space without its encryption.
func (w *world) plain(owner string) map[string][]byte {
	w.t.Helper()
	id := w.id(owner)
	h, err := space.ReadHeader(w.t.Context(), w.mem, id)
	require.NoError(w.t, err)
	key, err := seal.NewKeys(w.keys, w.clock, func() time.Duration { return 0 }).Open(w.t.Context(), id.Prefix(), h.KeySealed)
	require.NoError(w.t, err)
	out := map[string][]byte{}
	for _, k := range w.mem.under(id.Key("")) {
		name := strings.TrimPrefix(k, id.Key(""))
		if name == space.HeaderName {
			continue
		}
		b, err := io.ReadAll(seal.Decrypt(key, id.Object(name), bytes.NewReader(w.mem.objects[k])))
		require.NoError(w.t, err, name)
		out[name] = b
	}
	return out
}

// whole checks that every object that the state names is there and reads, and that nothing else is under v/ when
// strict is set.
func (w *world) whole(owner string, strict bool) {
	w.t.Helper()
	st, all := w.state(owner), w.plain(owner)
	named := st.Objects()
	for name := range named {
		require.Contains(w.t, all, name)
	}
	if strict {
		for name := range all {
			if strings.HasPrefix(name, "v/") {
				require.True(w.t, named[name], "an object that nothing names")
			}
		}
	}
}
