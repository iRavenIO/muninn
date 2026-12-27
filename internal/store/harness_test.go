package store

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/sealer"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/template"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func init() {
	read := []string{"muninn.spaces.read", "muninn.shared.read"}
	authz.RegisterRole("reader", read...)
	authz.RegisterRole("developer", append(slices.Clone(read), "muninn.shared.write")...)
	authz.RegisterRole("admin", append(slices.Clone(read), "muninn.shared.write", "muninn.shared.manage", "muninn.config.write")...)
	authz.RegisterRole("owner", append(slices.Clone(read), "muninn.shared.write", "muninn.shared.manage", "muninn.config.write", "muninn.content.read")...)
}

// memory is an object store in memory. wrap, if set, is what a reader of an object is given.
type memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	clock   clock.Clock
	made    map[string]time.Time
	onPut   func(key string, r io.Reader) io.Reader
	onGet   func(key string, r io.Reader) io.Reader
	onList  func()
}

func (m *memory) Get(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, errs.New("not_found")
	}
	var r io.Reader = bytes.NewReader(o)
	if m.onGet != nil {
		r = m.onGet(key, r)
	}
	return io.NopCloser(r), nil
}

func (m *memory) GetRange(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok || offset < 0 || length < 1 || offset >= int64(len(o)) {
		return nil, errs.New("not_found")
	}
	return io.NopCloser(bytes.NewReader(o[offset:min(offset+length, int64(len(o)))])), nil
}

func (m *memory) write(key string, r io.Reader, size int64, absent bool) (bool, error) {
	if m.onPut != nil {
		r = m.onPut(key, r)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return false, err
	}
	if size >= 0 && int64(len(b)) < size {
		return false, errs.New("store_unavailable", map[string]any{"store": "object"})
	}
	if size >= 0 {
		b = b[:size]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objects[key]; ok && absent {
		return false, nil
	}
	m.objects[key], m.made[key] = b, m.clock.Now()
	return true, nil
}

func (m *memory) Put(_ context.Context, key string, r io.Reader, size int64) error {
	_, err := m.write(key, r, size, false)
	return err
}

func (m *memory) PutIfAbsent(_ context.Context, key string, r io.Reader, size int64) (bool, error) {
	return m.write(key, r, size, true)
}

func (m *memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memory) List(_ context.Context, prefix, after string) ([]blob.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onList != nil && strings.HasSuffix(prefix, "/log/") {
		m.onList()
	}
	var out []blob.Object
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			out = append(out, blob.Object{Key: k, Size: int64(len(o)), Modified: m.made[k]})
		}
	}
	slices.SortFunc(out, func(a, b blob.Object) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// under lists the keys that hold part.
func (m *memory) under(part string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objects {
		if strings.Contains(k, part) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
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
	if sealed == "no key" {
		return nil, sealer.ErrOpen // a damaged one: the key service is there and cannot open it
	}
	return nil, errs.New("key_service_unavailable")
}

type shared struct{ m map[string]domain.SharedSpace }

func (s shared) Get(_ context.Context, id string) (domain.SharedSpace, bool, error) {
	v, ok := s.m[id]
	return v, ok, nil
}

func (s shared) List(context.Context) ([]domain.SharedSpace, error) {
	var out []domain.SharedSpace
	for _, v := range s.m {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b domain.SharedSpace) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// world is the service `store` over fakes, answering real requests.
type world struct {
	t      *testing.T
	clock  *testkit.FakeClock
	mem    *memory
	issuer *testkit.Issuer
	gate   *who.Gate
	base   string
	tenant string
	shared shared
	limits space.Limits
	mode   string
	user   string // a user with a published record
	token  string // the user's own sign-in
	h      *Handlers
	// ticks gives the timer of each request that waits for a change; sending on it lets the request look.
	ticks    chan chan time.Time
	stop     chan struct{}
	consents *consents
	srv      *httptest.Server
}

// consents says what the world holds of members' consents: only whether one is live is asked here.
type consents struct {
	who.Consents
	live atomic.Bool
}

func (c *consents) Live(context.Context, string, string, time.Time) (string, bool, error) {
	return "req_1", c.live.Load(), nil
}

func newWorld(t *testing.T) *world {
	t.Helper()
	clk := testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	c := testkit.Cache(clk)
	issuer := testkit.NewIssuer(t, c, clk)
	mem := &memory{objects: map[string][]byte{}, made: map[string]time.Time{}, clock: clk}
	w := &world{t: t, clock: clk, mem: mem, issuer: issuer, tenant: issuer.Tenant, shared: shared{map[string]domain.SharedSpace{}},
		limits: space.Limits{SpaceBytes: 1 << 30, FileBytes: 8 << 20}, mode: "logged"}
	keys := &keyService{m: map[string][2]string{}}
	holder := func() *seal.Keys { return seal.NewKeys(keys, clk, func() time.Duration { return 1000 * time.Hour }) }
	yes := func() bool { return true }
	q := testkit.Queue(issuer.Tenant, clk)
	w.gate = &who.Gate{
		Spaces: &space.Spaces{Objects: mem, Cache: c, Queue: q, Keys: holder(), Clock: clk, Conditional: yes,
			Limits: func(bool) space.Limits { return w.limits }, CacheBytes: func() int64 { return 1 << 30 },
			Hold: func() time.Duration { return 1000 * time.Hour },
			Lock: (&space.CacheLock{Cache: unlocking{c}, Clock: clock.System{}}).Take},
		Creator: &space.Creator{Objects: mem, Keys: holder(), Clock: clk, Conditional: yes},
		Users:   issuer.Verifier(), Shared: w.shared, Queue: q, Clock: clk, Tenant: issuer.Tenant, BaseURL: issuer.Base,
		MembersAccess: func() string { return w.mode }, ConsentHours: func() int64 { return 24 },
		Deleted:   whotest.NobodyDeleted{},
		Orders:    &whotest.Orders{},
		Templates: &whotest.Templates{}, Files: &template.Maker{ExecTime: func() time.Duration { return time.Minute },
			TableBytes: func() int64 { return 8 << 20 }, Limits: func(bool) space.Limits { return w.limits }, Clock: clk},
	}
	router := authz.NewRouter(authz.Deps{Limits: httpx.Limits{Product: "muninn", Cache: c, Clock: clk, Proxies: 1},
		BaseURL: issuer.Base, InstallState: func(context.Context) (string, error) { return "installed", nil },
		Verifier: issuer.Verifier()})
	w.consents = &consents{}
	w.gate.Consents = w.consents
	w.ticks, w.stop = make(chan chan time.Time, 1000), make(chan struct{})
	w.h = &Handlers{Gate: w.gate, Stop: w.stop, After: func(time.Duration) <-chan time.Time {
		c := make(chan time.Time, 1)
		w.ticks <- c
		return c
	}}
	w.h.Routes(router)
	srv := httptest.NewServer(router.Public())
	w.srv = srv
	t.Cleanup(srv.Close)
	w.base = srv.URL
	w.user = ids.New("usr")
	issuer.User(t, w.user, nil)
	w.token = issuer.Token(t, map[string]any{"sub": w.user})
	return w
}

// member is the sign-in of a member of the panel.
func (w *world) member(role string) (string, string) {
	id := ids.New("usr")
	return id, w.issuer.Token(w.t, map[string]any{"sub": id, "role": role})
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

func (a answer) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(a.body, &m), "%s", a.body)
	return m
}

func (a answer) code(t *testing.T) string {
	t.Helper()
	e, _ := a.json(t)["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func (a answer) detail(t *testing.T, name string) any {
	t.Helper()
	e, _ := a.json(t)["error"].(map[string]any)
	d, _ := e["details"].(map[string]any)
	return d[name]
}

// do sends one request; headers come in pairs.
func (w *world) do(token, method, path string, body io.Reader, headers ...string) answer {
	w.t.Helper()
	req, err := http.NewRequestWithContext(w.t.Context(), method, w.base+path, body)
	require.NoError(w.t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(w.t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(w.t, err)
	return answer{res.StatusCode, res.Header, b}
}

const root = "/muninn/v1/spaces"

// at is the address of a file of the caller's own space, by its path.
func at(path string) string { return root + "/me/files/path:" + url.PathEscape(path) }

func byID(id string) string { return root + "/me/files/" + id }

func (w *world) put(path string, base int, body string, headers ...string) answer {
	w.t.Helper()
	return w.do(w.token, "PUT", at(path), strings.NewReader(body), append([]string{"odin-base", strconv.Itoa(base)}, headers...)...)
}

// file writes a new version and gives the file's id.
func (w *world) file(path string, base int, body string) string {
	w.t.Helper()
	got := w.put(path, base, body)
	require.Contains(w.t, []int{200, 201}, got.status, "%s", got.body)
	return got.json(w.t)["file"].(map[string]any)["id"].(string)
}

func (w *world) post(path, body string, headers ...string) answer {
	w.t.Helper()
	return w.do(w.token, "POST", path, strings.NewReader(body), append([]string{"Content-Type", "application/json"}, headers...)...)
}

func (w *world) get(path string, headers ...string) answer {
	w.t.Helper()
	return w.do(w.token, "GET", path, nil, headers...)
}

type part struct{ name, body string }

// commit sends several changes; the list is the JSON of the part `changes`.
func (w *world) commit(list string, parts []part, headers ...string) answer {
	w.t.Helper()
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	add := func(name, body string) {
		p, err := m.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="` + name + `"`}})
		require.NoError(w.t, err)
		_, err = p.Write([]byte(body))
		require.NoError(w.t, err)
	}
	add("changes", list)
	for _, p := range parts {
		add(p.name, p.body)
	}
	require.NoError(w.t, m.Close())
	return w.do(w.token, "POST", root+"/me/commits", &b, append([]string{"Content-Type", m.FormDataContentType()}, headers...)...)
}

// versions are the objects of versions that the store holds.
func (w *world) versions() []string { return w.mem.under("/v/") }

func paths(t *testing.T, a answer) []string {
	t.Helper()
	require.Equal(t, 200, a.status, "%s", a.body)
	out := []string{}
	for _, f := range a.json(t)["files"].([]any) {
		out = append(out, f.(map[string]any)["path"].(string))
	}
	return out
}

// open sends a request and leaves the body to be read.
func (w *world) open(path string) *http.Response {
	w.t.Helper()
	req, err := http.NewRequestWithContext(w.t.Context(), "GET", w.base+path, nil)
	require.NoError(w.t, err)
	req.Header.Set("Authorization", "Bearer "+w.token)
	res, err := http.DefaultClient.Do(req)
	require.NoError(w.t, err)
	return res
}

// limitWrites serves the routes again behind a server with a write limit.
func (w *world) limitWrites(d time.Duration) {
	srv := httptest.NewUnstartedServer(w.srv.Config.Handler)
	srv.Config.WriteTimeout = d
	srv.Start()
	w.t.Cleanup(srv.Close)
	w.base = srv.URL
}

func sortedFiles(st *domain.State) []string { return slices.Sorted(maps.Keys(st.Files)) }

// unlocking is the fake cache with the one script that gives a lock back.
type unlocking struct{ cache.Client }

func (u unlocking) Run(ctx context.Context, _ *cache.Script, keys []string, args ...any) (any, error) {
	v, ok, err := u.Get(ctx, keys[0])
	if err != nil || !ok || v != args[0] {
		return int64(0), err
	}
	return int64(1), u.Del(ctx, keys[0])
}
