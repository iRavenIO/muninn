package data

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/store"
	"github.com/iRavenIO/muninn/internal/who"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/authz"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func init() {
	authz.RegisterRole("reader", "muninn.spaces.read", "muninn.shared.read")
	authz.RegisterRole("developer", "muninn.spaces.read", "muninn.shared.read", "muninn.shared.write")
	authz.RegisterRole("owner", "muninn.spaces.read", "muninn.shared.read", "muninn.shared.write", "muninn.content.read")
}

// memory is an object store in memory.
type memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	made    map[string]time.Time
	clock   clock.Clock
	// meet, if set, is asked before each request: an error is the store's answer, and the request does nothing.
	meet func(op, key string) error
}

func (m *memory) met(op, key string) error {
	m.mu.Lock()
	f := m.meet
	m.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(op, key)
}

func (m *memory) meets(f func(op, key string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.meet = f
}

// under are the names of the objects that hold part.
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

func (m *memory) Get(_ context.Context, key string) (io.ReadCloser, error) {
	if err := m.met("get", key); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, errs.New("not_found")
	}
	return io.NopCloser(bytes.NewReader(o)), nil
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
	b, err := io.ReadAll(r)
	if err != nil {
		return false, err
	}
	if err := m.met("put", key); err != nil {
		return false, err
	}
	if size >= 0 && int64(len(b)) != size {
		return false, errs.New("store_unavailable", map[string]any{"store": "object"})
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
	if err := m.met("delete", key); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memory) List(_ context.Context, prefix, after string) ([]blob.Object, error) {
	if err := m.met("list", prefix); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []blob.Object
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			out = append(out, blob.Object{Key: k, Size: int64(len(o)), Modified: m.made[k]})
		}
	}
	slices.SortFunc(out, func(a, b blob.Object) int { return strings.Compare(a.Key, b.Key) })
	return out[:min(len(out), 1000)], nil
}

type keyService struct {
	mu   sync.Mutex
	m    map[string][2]string
	down bool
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
	if v, ok := s.m[sealed]; ok && v[1] == aad && !s.down {
		return []byte(v[0]), nil
	}
	return nil, errs.New("key_service_unavailable")
}

type shared map[string]domain.SharedSpace

func (s shared) Get(_ context.Context, id string) (domain.SharedSpace, bool, error) {
	v, ok := s[id]
	return v, ok, nil
}

func (s shared) List(context.Context) ([]domain.SharedSpace, error) { return nil, nil }

type noConsents struct{ who.Consents }

func (noConsents) Live(context.Context, string, string, time.Time) (string, bool, error) {
	return "", false, nil
}

// world is the services `store` and `data` over fakes, answering real requests.
type world struct {
	t      *testing.T
	mem    *memory
	issuer *testkit.Issuer
	base   string
	user   string
	token  string
	shared shared
	h      *Handlers
	mode   string
	queue  *testkit.FakeQueue
	cache  *testkit.FakeCache
	kept   *losing // the cache that holds the answers of Idempotency-Keys
	keys   *keyService
	// bytes is how large a space may be, and fileBytes how large a file.
	bytes, fileBytes int64
}

// losing is a cache that can lose all it has.
type losing struct{ *testkit.FakeCache }

func newWorld(t *testing.T) *world {
	t.Helper()
	clk := testkit.Clock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
	c := testkit.Cache(clk)
	issuer := testkit.NewIssuer(t, c, clk)
	mem := &memory{objects: map[string][]byte{}, made: map[string]time.Time{}, clock: clk}
	w := &world{t: t, mem: mem, issuer: issuer, shared: shared{}, mode: "logged"}
	keys := &keyService{m: map[string][2]string{}}
	long := func() time.Duration { return 1000 * time.Hour }
	holder := func() *seal.Keys { return seal.NewKeys(keys, clk, long) }
	yes := func() bool { return true }
	q := testkit.Queue(issuer.Tenant, clk)
	w.keys = keys
	w.kept = &losing{testkit.Cache(clk)}
	w.queue, w.cache, w.bytes, w.fileBytes = q, c, 1<<30, 100<<20
	gate := &who.Gate{
		Spaces: &space.Spaces{Objects: mem, Cache: c, Queue: q, Keys: holder(), Clock: clk, Conditional: yes,
			Limits:     func(bool) space.Limits { return space.Limits{SpaceBytes: w.bytes, FileBytes: w.fileBytes} },
			CacheBytes: func() int64 { return 1 << 30 }, Hold: long},
		Creator: &space.Creator{Objects: mem, Keys: holder(), Clock: clk, Conditional: yes},
		Users:   issuer.Verifier(), Shared: w.shared, Queue: q, Clock: clk, Tenant: issuer.Tenant, BaseURL: issuer.Base,
		MembersAccess: func() string { return w.mode }, ConsentHours: func() int64 { return 24 }, Consents: noConsents{},
		Templates: &whotest.Templates{}, Deleted: whotest.NobodyDeleted{}, Orders: &whotest.Orders{},
	}
	router := authz.NewRouter(authz.Deps{Limits: httpx.Limits{Product: "muninn", Cache: w.kept, Clock: clk, Proxies: 1},
		BaseURL: issuer.Base, InstallState: func(context.Context) (string, error) { return "installed", nil },
		Verifier: issuer.Verifier()})
	w.h = &Handlers{Gate: gate, QueryTime: func() time.Duration { return 30 * time.Second },
		ExecTime: func() time.Duration { return 30 * time.Second }, TableBytes: func() int64 { return 64 << 20 },
		MemoryBytes: func() int64 { return 1 << 30 }, MaxItems: func() int64 { return 200_000 }}
	w.h.Routes(router)
	(&store.Handlers{Gate: gate}).Routes(router)
	srv := httptest.NewServer(router.Public())
	t.Cleanup(srv.Close)
	w.base = srv.URL
	w.user = ids.New("usr")
	issuer.User(t, w.user, nil)
	w.token = issuer.Token(t, map[string]any{"sub": w.user})
	return w
}

var spaceID = space.NewID

// make gives a shared space its header, as the service `store` does when it is added.
func (w *world) make(space string) {
	w.t.Helper()
	id, err := spaceID(w.issuer.Tenant, space)
	require.NoError(w.t, err)
	_, err = w.h.Gate.Creator.Create(w.t.Context(), id)
	require.NoError(w.t, err)
}

// put writes a file as what looks after collections does, whatever is in it, and gives its id.
func (w *world) put(path, body string) string {
	w.t.Helper()
	a, err := w.h.Gate.Resolve(w.t.Context(), credential.Caller{Kind: credential.User, User: w.user}, "me", true)
	require.NoError(w.t, err)
	wr, err := a.Write()
	require.NoError(w.t, err)
	_, r, err := wr.Commit(w.t.Context(), []space.Change{{Op: domain.OpPut, Path: path, Kind: domain.KindVectors,
		Body: strings.NewReader(body), Size: int64(len(body))}}, space.InCollections)
	require.NoError(w.t, err)
	return r[0].File
}

func (w *world) member(role string) string {
	return w.issuer.Token(w.t, map[string]any{"sub": ids.New("usr"), "role": role})
}

type answer struct {
	status int
	body   []byte
}

func (a answer) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(a.body, &m), "%s", a.body)
	return m
}

// said is the code of an error, and its reason if it has one.
func (a answer) said(t *testing.T) string {
	t.Helper()
	e, _ := a.json(t)["error"].(map[string]any)
	s, _ := e["code"].(string)
	d, _ := e["details"].(map[string]any)
	if r, ok := d["reason"].(string); ok {
		s += " " + r
	}
	return s
}

const root = "/muninn/v1/spaces/"

func (w *world) do(token, method, path, body string, headers ...string) answer {
	w.t.Helper()
	req, err := http.NewRequestWithContext(w.t.Context(), method, w.base+root+path, strings.NewReader(body))
	require.NoError(w.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(w.t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(w.t, err)
	return answer{res.StatusCode, b}
}

func (w *world) post(path string, body map[string]any, headers ...string) answer {
	w.t.Helper()
	b, err := json.Marshal(body)
	require.NoError(w.t, err)
	return w.do(w.token, "POST", path, string(b), headers...)
}

// create makes a table file in the caller's own space and gives its id.
func (w *world) create(path string, statements ...string) string {
	w.t.Helper()
	got := w.post("me/sql/create", map[string]any{"path": path, "statements": list(statements...)})
	require.Equal(w.t, 201, got.status, "%s", got.body)
	return got.json(w.t)["file"].(map[string]any)["id"].(string)
}

func list(statements ...string) []any {
	out := []any{}
	for _, s := range statements {
		out = append(out, map[string]any{"sql": s})
	}
	return out
}

func (w *world) exec(file string, base int, statements ...string) answer {
	w.t.Helper()
	return w.post("me/sql/exec", map[string]any{"file": file, "base": base, "statements": list(statements...)})
}

func (w *world) query(file, sql string, params ...any) answer {
	w.t.Helper()
	return w.post("me/sql/query", map[string]any{"file": file, "sql": sql, "params": append([]any{}, params...)})
}

// rows is what a query answers, as JSON.
func (w *world) rows(file, sql string, params ...any) string {
	w.t.Helper()
	got := w.query(file, sql, params...)
	require.Equal(w.t, 200, got.status, "%s", got.body)
	b, err := json.Marshal(got.json(w.t)["rows"])
	require.NoError(w.t, err)
	return string(b)
}

func folderNames(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out, err
}
