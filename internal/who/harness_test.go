package who

import (
	"bytes"
	"context"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func init() {
	// The permissions of the roles, as far as the decision reads them.
	read := []string{"muninn.spaces.read", "muninn.shared.read"}
	authz.RegisterRole("reader", read...)
	authz.RegisterRole("developer", append(slices.Clone(read), "muninn.shared.write")...)
	authz.RegisterRole("admin", append(slices.Clone(read), "muninn.shared.write", "muninn.shared.manage")...)
	authz.RegisterRole("owner", append(slices.Clone(read), "muninn.shared.write", "muninn.content.read")...)
}

// memory is an object store in memory that keeps the order of what was asked of it.
type memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	asked   []string         // "op key"
	failPut string           // a put of a key that holds this fails
	down    bool             // every call fails
	onPut   func(key string) // runs before a write arrives
}

func (m *memory) note(op, key string) { m.asked = append(m.asked, op+" "+key) }

func (m *memory) Get(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.note("get", key)
	if m.down {
		return nil, errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	o, ok := m.objects[key]
	if !ok {
		return nil, errs.New("not_found")
	}
	return io.NopCloser(bytes.NewReader(o)), nil
}

func (m *memory) write(key string, r io.Reader, absent bool) (bool, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return false, err
	}
	if m.onPut != nil {
		m.onPut(key)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.note("put", key)
	if m.down {
		return false, errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	if m.failPut != "" && strings.Contains(key, m.failPut) {
		return false, errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	if _, ok := m.objects[key]; ok && absent {
		return false, nil
	}
	m.objects[key] = b
	return true, nil
}

func (m *memory) Put(_ context.Context, key string, r io.Reader, _ int64) error {
	_, err := m.write(key, r, false)
	return err
}

func (m *memory) PutIfAbsent(_ context.Context, key string, r io.Reader, _ int64) (bool, error) {
	return m.write(key, r, true)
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

func (m *memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	delete(m.objects, key)
	return nil
}

func (m *memory) List(_ context.Context, prefix, after string) ([]blob.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []blob.Object
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			out = append(out, blob.Object{Key: k})
		}
	}
	slices.SortFunc(out, func(a, b blob.Object) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

func (m *memory) under(part string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objects {
		if strings.Contains(k, part) {
			out = append(out, k)
		}
	}
	return out
}

type keyService struct {
	mu sync.Mutex
	m  map[string][2]string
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
	if v, ok := s.m[sealed]; ok && v[1] == aad {
		return []byte(v[0]), nil
	}
	return nil, errs.New("key_service_unavailable")
}

// users are the published records.
type users struct {
	mu  sync.Mutex
	m   map[string]credential.Published
	err error
}

func (u *users) Published(_ context.Context, id string) (credential.Published, bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	p, ok := u.m[id]
	return p, ok, u.err
}

// publishedIn is a cache in which the records of users stand as Heimdall publishes them.
type publishedIn struct {
	*testkit.FakeCache
	users *users
}

func (r publishedIn) Get(ctx context.Context, key string) (string, bool, error) {
	if id, is := strings.CutPrefix(key, testkit.UserEntry("")); is {
		if _, there, err := r.users.Published(ctx, id); there || err != nil {
			return `{"v":1}`, there, err
		}
	}
	return r.FakeCache.Get(ctx, key)
}

// deletedUsers is the table of deleted users in memory, with the conditions of its statements.
type deletedUsers struct {
	mu    sync.Mutex
	rows  map[string]*deletedRow
	order []string // what was done, "add id" and so on
	asked int      // how often somebody asked whether a user is in it
	err   error
}

type deletedRow struct {
	domain.DeletedUser
	next time.Time
	done bool
}

func (d *deletedUsers) note(op, user string) error {
	if d.err == nil {
		d.order = append(d.order, op+" "+user)
	}
	return d.err
}

func (d *deletedUsers) Add(_ context.Context, user string, at time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.note("add", user); err != nil {
		return err
	}
	if d.rows == nil {
		d.rows = map[string]*deletedRow{}
	}
	if r := d.rows[user]; r == nil || r.done {
		d.rows[user] = &deletedRow{DeletedUser: domain.DeletedUser{ID: user, Since: at}, next: at}
	}
	return nil
}

func (d *deletedUsers) Known(_ context.Context, user string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked++
	return d.rows[user] != nil, d.err
}

func (d *deletedUsers) Again(_ context.Context, user string, at time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r := d.rows[user]; r != nil && r.done && d.err == nil {
		d.rows[user] = &deletedRow{DeletedUser: domain.DeletedUser{ID: user, Since: at}, next: at}
	}
	return d.err
}

func (d *deletedUsers) Due(_ context.Context, now time.Time, limit int) ([]domain.DeletedUser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []domain.DeletedUser
	for _, r := range d.rows {
		if !r.done && !r.next.After(now) && len(out) < limit {
			out = append(out, r.DeletedUser)
		}
	}
	return out, d.err
}

func (d *deletedUsers) Later(_ context.Context, user string, tries int, _, next time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.note("later", user); err != nil {
		return err
	}
	if r := d.rows[user]; r != nil && !r.done && r.Tries == tries {
		r.Tries, r.next = tries+1, next
	}
	return nil
}

func (d *deletedUsers) Done(_ context.Context, user string, _ time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.note("done", user); err != nil {
		return err
	}
	if r := d.rows[user]; r != nil {
		r.done = true
	}
	return nil
}

func (d *deletedUsers) Waiting(context.Context) (n int, since time.Time, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range d.rows {
		if r.done {
			continue
		}
		if n++; n == 1 || r.Since.Before(since) {
			since = r.Since
		}
	}
	return n, since, d.err
}

type shared map[string]domain.SharedSpace

func (s shared) List(context.Context) ([]domain.SharedSpace, error) {
	return slices.Collect(maps.Values(s)), nil
}

func (s shared) Get(_ context.Context, id string) (domain.SharedSpace, bool, error) {
	v, ok := s[id]
	return v, ok, nil
}

// consents is the table of requests in memory, with the conditions of its statements.
type consents struct {
	mu   sync.Mutex
	rows []domain.AccessRequest
	no   map[string]time.Time // when a request was refused, by its id
	err  error
}

func (s *consents) Ask(_ context.Context, r domain.AccessRequest) (domain.AccessRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.rows {
		if o.User == r.User && o.Member == r.Member && o.State == domain.Asked {
			return o, s.err
		}
	}
	for _, o := range s.rows {
		if o.User == r.User && o.Member == r.Member && o.State == domain.Refused {
			if left := s.no[o.ID].Add(domain.AskAgainAfter).Sub(r.AskedAt); left > 0 {
				return domain.AccessRequest{}, domain.TooSoon(left)
			}
		}
	}
	s.rows = append(s.rows, r)
	return r, s.err
}

func (s *consents) Get(_ context.Context, user, id string) (domain.AccessRequest, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.rows {
		if o.User == user && o.ID == id {
			return o, true, s.err
		}
	}
	return domain.AccessRequest{}, false, s.err
}

func (s *consents) List(_ context.Context, user string, limit int) ([]domain.AccessRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.AccessRequest
	for _, o := range slices.Backward(s.rows) {
		if o.User == user && len(out) < limit {
			out = append(out, o)
		}
	}
	return out, s.err
}

func (s *consents) Newest(_ context.Context, user, member string) (domain.AccessRequest, time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range slices.Backward(s.rows) {
		if o.User == user && o.Member == member {
			return o, s.no[o.ID], true, s.err
		}
	}
	return domain.AccessRequest{}, time.Time{}, false, s.err
}

func (s *consents) Answer(_ context.Context, user, id, state string, at, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == domain.Refused {
		if s.no == nil {
			s.no = map[string]time.Time{}
		}
		s.no[id] = at
	}
	for i, o := range s.rows {
		if o.User == user && o.ID == id && o.State == domain.Asked {
			s.rows[i].State, s.rows[i].Until = state, until
		}
	}
	return s.err
}

func (s *consents) End(_ context.Context, user, member string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, o := range s.rows {
		if o.User == user && o.Member == member && o.State == domain.Granted {
			s.rows[i].State = domain.Ended
		}
	}
	return s.err
}

func (s *consents) Forget(_ context.Context, user string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.rows = slices.DeleteFunc(s.rows, func(r domain.AccessRequest) bool { return r.User == user || r.Member == user })
	}
	return s.err
}

func (s *consents) Live(_ context.Context, user, member string, now time.Time) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", false, s.err
	}
	for _, o := range s.rows {
		if o.User == user && o.Member == member && o.State == domain.Granted && o.Until.After(now) {
			return o.ID, true, nil
		}
	}
	return "", false, nil
}

// world is one installation: what every copy of a service shares.
type world struct {
	t        *testing.T
	tenant   string
	clock    *testkit.FakeClock
	mem      *memory
	keys     *keyService
	users    *users
	shared   shared
	consents *consents
	deleted  *deletedUsers
	queue    *testkit.FakeQueue
	mode     string
	hours    int64
	// templates is also what makes their files.
	templates *whotest.Templates
}

func newWorld(t *testing.T) *world {
	t.Helper()
	clk := testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	tenant := ids.New("tnt")
	return &world{t: t, tenant: tenant, clock: clk, mem: &memory{objects: map[string][]byte{}},
		keys: &keyService{m: map[string][2]string{}}, users: &users{m: map[string]credential.Published{}},
		shared: shared{}, consents: &consents{}, deleted: &deletedUsers{}, queue: testkit.Queue(tenant, clk), mode: "logged", hours: 24,
		templates: &whotest.Templates{}}
}

// gate is one copy of the store service.
func (w *world) gate() *Gate {
	holder := func() *seal.Keys {
		return seal.NewKeys(w.keys, w.clock, func() time.Duration { return time.Hour })
	}
	yes := func() bool { return true }
	return &Gate{
		Spaces: &space.Spaces{Objects: w.mem, Cache: publishedIn{testkit.Cache(w.clock), w.users}, Queue: w.queue, Keys: holder(), Clock: w.clock,
			Conditional: yes, Limits: func(bool) space.Limits { return space.Limits{SpaceBytes: 1 << 30, FileBytes: 1 << 20} },
			CacheBytes: func() int64 { return 1 << 30 }, Hold: func() time.Duration { return time.Hour }},
		Creator: &space.Creator{Objects: w.mem, Keys: holder(), Clock: w.clock, Conditional: yes},
		Users:   w.users, Shared: w.shared, Consents: w.consents, Deleted: w.deleted, Orders: &whotest.Orders{}, Queue: w.queue, Clock: w.clock,
		Tenant: w.tenant, BaseURL: "https://odin.test", Templates: w.templates, Files: w.templates,
		MembersAccess: func() string { return w.mode }, ConsentHours: func() int64 { return w.hours },
	}
}

// user is a user with a published record.
func (w *world) user(groups ...string) string {
	id := ids.New("usr")
	w.users.m[id] = credential.Published{Groups: groups}
	return id
}

// The kinds of callers.
func signedIn(user string, groups ...string) credential.Caller {
	return credential.Caller{Kind: credential.User, User: user, Groups: groups}
}

func member(role string) credential.Caller {
	return credential.Caller{Kind: credential.User, User: ids.New("usr"), Role: role}
}

func app(user string, scopes ...string) credential.Caller {
	return credential.Caller{Kind: credential.User, User: user, App: true, Scopes: scopes}
}

func ownKey(user string, scopes ...string) credential.Caller {
	return credential.Caller{Kind: credential.Key, Key: ids.New("key"), User: user, Scopes: scopes}
}

func actingKey(user string, scopes ...string) credential.Caller {
	return ownKey(user, append(scopes, credential.ActForUser)...)
}

func installationKey(scopes ...string) credential.Caller {
	return credential.Caller{Kind: credential.Key, Key: ids.New("key"), Scopes: scopes}
}

const route = "GET /muninn/v1/spaces/{space}/files/{file}"

// filled makes the user's space with one file and gives the file's id.
func (w *world) filled(user, body string) string {
	w.t.Helper()
	a, err := w.gate().Resolve(w.t.Context(), signedIn(user), "me", true)
	require.NoError(w.t, err)
	wr, err := a.Write()
	require.NoError(w.t, err)
	_, r, err := wr.Commit(w.t.Context(), []space.Change{put("notes/private.md", body)})
	require.NoError(w.t, err)
	return r[0].File
}

func put(path, body string) space.Change {
	return space.Change{Op: domain.OpPut, Path: path, Body: strings.NewReader(body), Size: int64(len(body))}
}

// open resolves for content and reads; it gives the first error.
func open(g *Gate, c credential.Caller, ref string, o Opening) (*Reader, error) {
	a, err := g.Resolve(context.Background(), c, ref, true)
	if err != nil {
		return nil, err
	}
	return a.Read(context.Background(), o)
}

func code(err error) string {
	var e *errs.Error
	if err == nil {
		return ""
	}
	if !errorsAs(err, &e) {
		return err.Error()
	}
	return e.Code
}

func details(err error) map[string]any {
	var e *errs.Error
	if !errorsAs(err, &e) {
		return nil
	}
	return e.Details
}
