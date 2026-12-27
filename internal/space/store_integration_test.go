//go:build integration

package space

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

type real struct {
	stack *testkit.Env
	store *blob.Store
	seal  *sealer.Sealer
}

// stack connects to the object store and the key service. What the test writes is removed, also when it fails.
func stack(t *testing.T) *real {
	t.Helper()
	env := testkit.Stack(t)
	s, err := sealer.OpenWithTokenFile(env.Var("ODIN_KEYSERVICE_URL"), env.KeyServiceTokenFile(), env.Name())
	require.NoError(t, err)
	r := &real{stack: env, store: env.Blob("muninn"), seal: s}
	t.Cleanup(func() {
		for _, key := range r.keys(t) {
			require.NoError(t, r.store.Delete(context.Background(), key))
		}
	})
	return r
}

// keys lists every object of Muninn under the test's tenant.
func (r *real) keys(t *testing.T) []string {
	t.Helper()
	var out []string
	for after := ""; ; {
		page, err := r.store.List(context.Background(), "", after)
		require.NoError(t, err)
		if len(page) == 0 {
			return out
		}
		for _, o := range page {
			out, after = append(out, o.Key), o.Key
		}
	}
}

// copyOfAService has its own holder of keys, as each copy of a service has.
func (r *real) copyOfAService() *Creator {
	keys := seal.NewKeys(r.seal, clock.System{}, func() time.Duration { return time.Minute })
	return &Creator{Objects: r.store, Keys: keys, Clock: clock.System{}, Conditional: func() bool { return true }}
}

func (r *real) id(t *testing.T, prefix string) ID {
	t.Helper()
	id, err := NewID(r.stack.Tenant, ids.New(prefix))
	require.NoError(t, err)
	return id
}

func (r *real) write(t *testing.T, c *Creator, id ID, h Header, name string, plain []byte) {
	t.Helper()
	key, err := c.Keys.Open(t.Context(), id.Prefix(), h.KeySealed)
	require.NoError(t, err)
	defer clear(key)
	require.NoError(t, r.store.Put(t.Context(), id.Key(name), seal.Encrypt(key, id.Object(name), bytes.NewReader(plain)), -1))
}

func (r *real) get(t *testing.T, key string) []byte {
	t.Helper()
	o, err := r.store.Get(t.Context(), key)
	require.NoError(t, err)
	defer func() { _ = o.Close() }()
	b, err := io.ReadAll(o)
	require.NoError(t, err)
	return b
}

func (r *real) read(t *testing.T, c *Creator, id ID, h Header, name string) ([]byte, error) {
	t.Helper()
	key, err := c.Keys.Open(t.Context(), id.Prefix(), h.KeySealed)
	require.NoError(t, err)
	defer clear(key)
	return io.ReadAll(seal.Decrypt(key, id.Object(name), bytes.NewReader(r.get(t, id.Key(name)))))
}

func TestCreate_TwoWritersAtTheStore(t *testing.T) {
	r := stack(t)
	// The object store of the stack honours a conditional write; without that this test would prove nothing.
	first, err := r.store.PutIfAbsent(t.Context(), "probe", strings.NewReader("a"), 1)
	require.NoError(t, err)
	require.True(t, first)
	second, err := r.store.PutIfAbsent(t.Context(), "probe", strings.NewReader("b"), 1)
	require.NoError(t, err)
	require.False(t, second)
	for range 10 {
		id := r.id(t, "usr")
		got := make([]Header, 4)
		var wg sync.WaitGroup
		for i := range got {
			c := r.copyOfAService()
			wg.Go(func() {
				h, err := c.Create(context.Background(), id)
				if err != nil {
					t.Error(err)
				}
				got[i] = h
			})
		}
		wg.Wait()
		for _, h := range got {
			require.Equal(t, got[0], h)
		}
	}
}

func TestWithoutSpaceObject_NothingOpens(t *testing.T) {
	r := stack(t)
	c := r.copyOfAService()
	id := r.id(t, "usr")
	h, err := c.Create(t.Context(), id)
	require.NoError(t, err)
	version, err := VersionName(ids.New("fil"), 1)
	require.NoError(t, err)
	plain := []byte("what the user wrote")
	for _, name := range []string{version, LogName(1), SnapName(1)} {
		r.write(t, c, id, h, name, plain)
		got, err := r.read(t, c, id, h, name)
		require.NoError(t, err)
		require.Equal(t, plain, got)
	}
	// The sealed key is in the header and in no other object.
	for _, key := range r.keys(t) {
		if key != id.Key(HeaderName) {
			require.NotContains(t, string(r.get(t, key)), h.KeySealed)
		}
	}
	// The key service gives this key for this space only.
	_, err = c.Keys.Open(t.Context(), r.id(t, "usr").Prefix(), h.KeySealed)
	require.ErrorIs(t, err, seal.ErrSpaceKey)

	require.NoError(t, r.store.Delete(t.Context(), id.Key(HeaderName)))
	later := r.copyOfAService()
	_, err = ReadHeader(t.Context(), r.store, id)
	require.True(t, errs.Is(err, "not_found"))
	// No key is made anew over what is there: it would open nothing of it.
	left := r.keys(t)
	_, err = later.Create(t.Context(), id)
	require.ErrorIs(t, err, ErrNotOpened)
	require.Equal(t, left, r.keys(t))
	// With another key nothing of before opens.
	object := r.get(t, id.Key(version))
	_, err = io.ReadAll(seal.Decrypt(make([]byte, 32), id.Object(version), bytes.NewReader(object)))
	require.ErrorIs(t, err, seal.ErrCorrupt)
}

// The patterns of the names of objects, under the tenant's and the product's path.
var objectName = regexp.MustCompile(`^(u/usr|s/spc)_[0-9a-z]{26}/(space|log/[0-9]{12}|snap/[0-9]{12}|` +
	`v/fil_[0-9a-z]{26}/[1-9][0-9]*-[0-9a-f]{8}|access/[0-9]{13}-[a-z]+_[0-9a-z]{26})$`)

func TestNoPathInAnyObjectName(t *testing.T) {
	r := stack(t)
	c := r.copyOfAService()
	paths := []string{"diary/a private thought.md", "money/salary.csv", "Zürich/plan.md"}
	written := 0
	for _, prefix := range []string{"usr", "spc"} {
		id := r.id(t, prefix)
		h, err := c.Create(t.Context(), id)
		require.NoError(t, err)
		written++
		for n, path := range paths {
			// A path lies only inside what is encrypted: the commit, the state and the file itself.
			inside := []byte(`{"path":"` + path + `"}`)
			version, err := VersionName(ids.New("fil"), n+1)
			require.NoError(t, err)
			for _, name := range []string{version, LogName(uint64(n + 1)), SnapName(uint64(n + 1))} {
				r.write(t, c, id, h, name, inside)
				written++
			}
		}
	}
	keys := r.keys(t)
	require.Len(t, keys, written)
	for _, key := range keys {
		require.Regexp(t, objectName, key)
		body := string(r.get(t, key))
		for _, path := range paths {
			for _, part := range strings.FieldsFunc(path, func(c rune) bool { return c == '/' || c == '.' || c == ' ' }) {
				if len(part) > 3 {
					require.NotContains(t, key, part)
					require.NotContains(t, body, part)
				}
			}
		}
	}
}
