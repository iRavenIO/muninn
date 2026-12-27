package space

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/blob"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// bucket is an object store in memory.
type bucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	// ignores is a store that writes over an object although it was asked not to.
	ignores bool
	// barrier, when set, holds the first readers back until all of them have looked.
	barrier *sync.WaitGroup
	looked  int
	putErr  error // answered after the object was written
}

func (b *bucket) Get(_ context.Context, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	o, ok := b.objects[key]
	wait := b.barrier != nil && b.looked < 2
	b.looked++
	b.mu.Unlock()
	if wait {
		b.barrier.Done()
		b.barrier.Wait()
	}
	if !ok {
		return nil, errs.New("not_found")
	}
	return io.NopCloser(bytes.NewReader(o)), nil
}

func (b *bucket) List(_ context.Context, prefix, after string) ([]blob.Object, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []blob.Object
	for k := range b.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			out = append(out, blob.Object{Key: k})
		}
	}
	return out, nil
}

func (b *bucket) PutIfAbsent(_ context.Context, key string, r io.Reader, size int64) (bool, error) {
	o, err := io.ReadAll(r)
	if err != nil || int64(len(o)) != size {
		return false, errors.New("bucket: not the size that was told")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.objects[key]; ok && !b.ignores {
		return false, nil
	}
	b.objects[key] = o
	return b.putErr == nil, b.putErr
}

// keyService seals by keeping, one value for one place.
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

func (s *keyService) Open(_ context.Context, _, sealedValue, aad string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[sealedValue]; ok && v[1] == aad {
		return []byte(v[0]), nil
	}
	return nil, sealer.ErrOpen
}

func creator(b *bucket, conditional bool, lock Lock) *Creator {
	clk := testkit.Clock(time.Date(2026, 1, 2, 3, 4, 5, 6_000_000, time.UTC))
	keys := seal.NewKeys(&keyService{m: map[string][2]string{}}, clk, func() time.Duration { return time.Minute })
	return &Creator{Objects: b, Keys: keys, Clock: clk, Conditional: func() bool { return conditional }, Lock: lock}
}

func userID(t *testing.T) ID {
	t.Helper()
	id, err := NewID(ids.New("tnt"), ids.New("usr"))
	require.NoError(t, err)
	return id
}

// twoAtOnce creates one space from two writers that both found none. Each has its own holder of keys, as two copies
// of a service have.
func twoAtOnce(t *testing.T, b *bucket, conditional bool, lock Lock) {
	t.Helper()
	b.barrier = &sync.WaitGroup{}
	b.barrier.Add(2)
	s := &keyService{m: map[string][2]string{}}
	id := userID(t)
	var got [2]Header
	var wg sync.WaitGroup
	for i := range got {
		c := creator(b, conditional, lock)
		c.Keys = seal.NewKeys(s, c.Clock, func() time.Duration { return time.Minute })
		wg.Go(func() {
			h, err := c.Create(context.Background(), id)
			if err != nil {
				t.Error(err)
			}
			got[i] = h
		})
	}
	wg.Wait()
	require.Len(t, b.objects, 1)
	require.Equal(t, got[0], got[1])
	require.NotEmpty(t, got[0].KeySealed)
}

func TestCreate_TwoWriters_OneHeader(t *testing.T) {
	twoAtOnce(t, &bucket{objects: map[string][]byte{}}, true, nil)
}

func TestCreate_StoreWithoutConditionalWrites_HoldsByTheLock(t *testing.T) {
	var mu sync.Mutex
	var names []string
	lock := func(ctx context.Context, name string) (Held, error) {
		mu.Lock()
		names = append(names, name)
		return Held{Context: ctx, Release: mu.Unlock, Keep: mu.Unlock}, nil
	}
	// The barrier holds both before the lock, so that each found no header when it looked first.
	twoAtOnce(t, &bucket{objects: map[string][]byte{}, ignores: true}, false, lock)
	require.Len(t, names, 2)
}

func TestCreate_StoreWithoutConditionalWrites_WithoutALock_Refused(t *testing.T) {
	b := &bucket{objects: map[string][]byte{}, ignores: true}
	_, err := creator(b, false, nil).Create(t.Context(), userID(t))
	require.Error(t, err)
	require.Empty(t, b.objects)
	busy := errs.New("cache_unavailable")
	_, err = creator(b, false, func(context.Context, string) (Held, error) { return Held{}, busy }).Create(t.Context(), userID(t))
	require.ErrorIs(t, err, busy)
	require.Empty(t, b.objects)
}

func TestCreate_HeaderAsSpecified_AndKeptAsItIs(t *testing.T) {
	b := &bucket{objects: map[string][]byte{}}
	c := creator(b, true, nil)
	id := userID(t)
	first, err := c.Create(t.Context(), id)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(b.objects[id.Key(HeaderName)], &raw))
	require.Equal(t, map[string]any{"v": 1.0, "kind": "user", "owner": id.Owner(), "made_at": "2026-01-02T03:04:05.006Z",
		"key_sealed": first.KeySealed, "template": nil, "migration_failed": nil}, raw)
	again, err := c.Create(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, first, again)
	// The key in the header is the key of this space.
	key, err := c.Keys.Open(t.Context(), id.Prefix(), first.KeySealed)
	require.NoError(t, err)
	require.Len(t, key, 32)

	shared, err := NewID(ids.New("tnt"), ids.New("spc"))
	require.NoError(t, err)
	h, err := c.Create(t.Context(), shared)
	require.NoError(t, err)
	require.Equal(t, "shared", h.Kind)
}

func TestCreate_WriteThatFailsAfterAll_GivesWhatIsThere(t *testing.T) {
	b := &bucket{objects: map[string][]byte{}, putErr: errs.New("store_unavailable")}
	h, err := creator(b, true, nil).Create(t.Context(), userID(t))
	require.NoError(t, err)
	require.NotEmpty(t, h.KeySealed)
}

func TestReadHeader_OfAWrongForm_Refused(t *testing.T) {
	id := userID(t)
	good := `{"v":1,"kind":"user","owner":"` + id.Owner() + `","made_at":"x","key_sealed":"s"}`
	for _, bad := range []string{"", "{", `{}`, `{"v":2,"kind":"user","owner":"` + id.Owner() + `","key_sealed":"s"}`,
		`{"v":1,"kind":"shared","owner":"` + id.Owner() + `","key_sealed":"s"}`,
		`{"v":1,"kind":"user","owner":"usr_other","key_sealed":"s"}`,
		`{"v":1,"kind":"user","owner":"` + id.Owner() + `","key_sealed":""}`, good + string(make([]byte, 1<<16))} {
		b := &bucket{objects: map[string][]byte{id.Key(HeaderName): []byte(bad)}}
		_, err := ReadHeader(t.Context(), b, id)
		require.ErrorIs(t, err, ErrHeader)
		require.True(t, errs.Is(err, "internal_error"))
		// A header that is there and wrong is not written over.
		_, err = creator(b, true, nil).Create(t.Context(), id)
		require.ErrorIs(t, err, ErrHeader)
		require.Equal(t, bad, string(b.objects[id.Key(HeaderName)]))
	}
	_, err := ReadHeader(t.Context(), &bucket{objects: map[string][]byte{id.Key(HeaderName): []byte(good)}}, id)
	require.NoError(t, err)
}

func TestNames(t *testing.T) {
	tenant, user, file := ids.New("tnt"), ids.New("usr"), ids.New("fil")
	id, err := NewID(tenant, user)
	require.NoError(t, err)
	require.Equal(t, tenant+"/muninn/u/"+user+"/", id.Prefix())
	require.Equal(t, "u/"+user+"/space", id.Key(HeaderName))
	require.Equal(t, id.Prefix()+"space", id.Object(HeaderName))
	require.Equal(t, "log/000000000042", LogName(42))
	require.Equal(t, "snap/000000000200", SnapName(200))
	a, err := VersionName(file, 3)
	require.NoError(t, err)
	require.Regexp(t, regexp.MustCompile(`^v/`+file+`/3-[0-9a-f]{8}$`), a)
	b, err := VersionName(file, 3)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	// Only ids and numbers can get into a name.
	for _, bad := range []string{"", "notes/a.md", "fil_x", user} {
		_, err := VersionName(bad, 1)
		require.Error(t, err, bad)
	}
	_, err = VersionName(file, 0)
	require.Error(t, err)
	for _, c := range [][2]string{{"tnt_1", user}, {tenant, "usr_1"}, {tenant, file}, {tenant, "../x"}, {user, user}, {tenant, ""}} {
		_, err := NewID(c[0], c[1])
		require.Error(t, err, c)
	}
}

func (b *bucket) Put(_ context.Context, key string, r io.Reader, _ int64) error {
	o, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key] = o
	return b.putErr
}
