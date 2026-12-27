package seal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

const prefix = "tnt_1/muninn/u/usr_1/"

// keyService stands for the key service: it keeps what it sealed and gives it back only for the same place.
type keyService struct {
	mu            sync.Mutex
	held          map[string]struct{ plain, aad string }
	seals, opens  []string // "<transit key> <aad>"
	down          bool
	gate, entered chan struct{} // when set, an opening tells that it began and waits
}

func newKeyService() *keyService { return &keyService{held: map[string]struct{ plain, aad string }{}} }

func (s *keyService) Seal(_ context.Context, key string, plain []byte, aad string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return "", errs.New("key_service_unavailable")
	}
	s.seals = append(s.seals, key+" "+aad)
	out := fmt.Sprintf("fake:%d", len(s.seals))
	s.held[out] = struct{ plain, aad string }{string(plain), aad}
	return out, nil
}

func (s *keyService) Open(ctx context.Context, key, sealedValue, aad string) ([]byte, error) {
	s.mu.Lock()
	gate, entered := s.gate, s.entered
	s.opens = append(s.opens, key+" "+aad)
	s.mu.Unlock()
	if gate != nil {
		entered <- struct{}{}
		<-gate
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, errs.New("key_service_unavailable")
	}
	v, ok := s.held[sealedValue]
	if !ok || v.aad != aad {
		return nil, sealer.ErrOpen
	}
	return []byte(v.plain), nil
}

func (s *keyService) openings() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.opens)
}

func newKeys(s Sealer) (*Keys, *testkit.FakeClock) {
	clk := testkit.Clock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	return NewKeys(s, clk, func() time.Duration { return 300 * time.Second }), clk
}

func made(t *testing.T, k *Keys, at string) string {
	t.Helper()
	s, err := k.Make(t.Context(), at)
	require.NoError(t, err)
	return s
}

// inside is the very slice the holder keeps, to see that it is overwritten.
func inside(t *testing.T, k *Keys, at string) []byte {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	e, ok := k.byPrefix[at]
	require.True(t, ok)
	return e.Value.(*held).key
}

func holds(k *Keys) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.byPrefix)
}

var zero = make([]byte, 32)

func TestSpaceKey_AADIsPrefix(t *testing.T) {
	s := newKeyService()
	k, _ := newKeys(s)
	sealedKey := made(t, k, prefix)
	require.Zero(t, holds(k), "a key that was only made is not held: it may not become the space's")
	key, err := k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	require.Len(t, key, 32)
	require.NotEqual(t, zero, key)
	require.Equal(t, []string{"odin-muninn-spaces " + prefix}, s.seals)
	require.Equal(t, []string{"odin-muninn-spaces " + prefix}, s.opens)
	// The sealed key of one space does not open under another's prefix, also while the first one is held.
	_, err = k.Open(t.Context(), "tnt_1/muninn/u/usr_2/", sealedKey)
	require.ErrorIs(t, err, ErrSpaceKey)
	// Each space has a key of its own.
	other, err := k.Open(t.Context(), "tnt_1/muninn/u/usr_2/", made(t, k, "tnt_1/muninn/u/usr_2/"))
	require.NoError(t, err)
	require.NotEqual(t, key, other)
}

// What is held is for one sealed key: another one for the same prefix is opened, not answered from memory.
func TestSpaceKey_AnotherSealedKey_Opened(t *testing.T) {
	s := newKeyService()
	k, _ := newKeys(s)
	first, second := made(t, k, prefix), made(t, k, prefix)
	a, err := k.Open(t.Context(), prefix, first)
	require.NoError(t, err)
	old := inside(t, k, prefix)
	b, err := k.Open(t.Context(), prefix, second)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	require.Equal(t, zero, old)
	require.Equal(t, 1, holds(k))
}

func TestSpaceKey_DroppedAfterHold_Zeroed(t *testing.T) {
	s := newKeyService()
	k, clk := newKeys(s)
	sealedKey := made(t, k, prefix)
	mine, err := k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	want := bytes.Clone(mine)
	kept := inside(t, k, prefix)
	clk.Add(299 * time.Second)
	k.Sweep()
	require.Equal(t, want, kept)
	_, err = k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	require.Equal(t, 1, s.openings(), "a use does not renew the hold, and within it the service is not asked")
	clk.Add(time.Second)
	k.Sweep()
	require.Equal(t, zero, kept)
	require.Zero(t, holds(k))
	require.Equal(t, want, mine, "the user of a key has a copy of its own")
	again, err := k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	require.Equal(t, want, again)
	require.Equal(t, 2, s.openings())
	// Also without a sweep a key that is past its hold is dropped, not given.
	kept = inside(t, k, prefix)
	clk.Add(time.Hour)
	_, err = k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	require.Equal(t, zero, kept)
	require.Equal(t, 3, s.openings())
}

func TestSpaceKey_Forgotten_Zeroed(t *testing.T) {
	s := newKeyService()
	k, _ := newKeys(s)
	const other = "tnt_1/muninn/u/usr_10/"
	sealedKey := made(t, k, prefix)
	mine, err := k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	want := bytes.Clone(mine)
	_, err = k.Open(t.Context(), other, made(t, k, other))
	require.NoError(t, err)
	kept := inside(t, k, prefix)
	k.Forget("tnt_1/muninn/u/usr_9/")
	k.Forget(prefix)
	require.Equal(t, zero, kept)
	require.Equal(t, want, mine, "the user of a key has a copy of its own")
	require.Equal(t, 1, holds(k), "the other space's key stays")
	asked := s.openings()
	again, err := k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	require.Equal(t, want, again)
	require.Equal(t, asked+1, s.openings())
}

func TestSpaceKey_AtMostTenThousand_OldestGoesFirst(t *testing.T) {
	s := newKeyService()
	k, _ := newKeys(s)
	open := func(i int) {
		at := fmt.Sprintf("p/%d/", i)
		_, err := k.Open(t.Context(), at, made(t, k, at))
		require.NoError(t, err)
	}
	open(0)
	open(1)
	first, second := inside(t, k, "p/0/"), inside(t, k, "p/1/")
	for i := 2; i <= 10_000; i++ {
		open(i)
	}
	require.Equal(t, 10_000, holds(k))
	require.Equal(t, zero, first)
	require.NotEqual(t, zero, second)
}

func TestSpaceKey_ZeroedAtStop(t *testing.T) {
	s := newKeyService()
	k, _ := newKeys(s)
	sealedKey := made(t, k, prefix)
	_, err := k.Open(t.Context(), prefix, sealedKey)
	require.NoError(t, err)
	kept := inside(t, k, prefix)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { k.Run(ctx); close(done) }()
	stop()
	<-done
	require.Equal(t, zero, kept)
	require.Zero(t, holds(k))
	_, err = k.Open(t.Context(), prefix, sealedKey)
	require.Error(t, err)
	require.Zero(t, holds(k))

	// An opening that runs while the holder stops leaves nothing held.
	k, _ = newKeys(s)
	s.gate, s.entered = make(chan struct{}), make(chan struct{})
	result := make(chan error)
	go func() { _, err := k.Open(context.Background(), prefix, sealedKey); result <- err }()
	<-s.entered
	k.Close()
	close(s.gate)
	require.Error(t, <-result)
	require.Zero(t, holds(k))
}

func TestSpaceKey_ManyAtOnce_ServiceAskedOnce(t *testing.T) {
	s := newKeyService()
	k, _ := newKeys(s)
	sealedKey := made(t, k, prefix)
	s.gate, s.entered = make(chan struct{}), make(chan struct{}, 100)
	// The first caller goes away while the service works; the opening goes on for the others.
	first, gone := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = k.Open(first, prefix, sealedKey) })
	<-s.entered
	gone()
	keys := make(chan []byte, 50)
	for range cap(keys) {
		wg.Go(func() {
			key, err := k.Open(context.Background(), prefix, sealedKey)
			if err == nil {
				keys <- key
			}
		})
	}
	// A caller that goes away while it waits does not wait on.
	left, leave := context.WithCancel(t.Context())
	leave()
	_, err := k.Open(left, prefix, sealedKey)
	require.ErrorIs(t, err, context.Canceled)
	close(s.gate)
	wg.Wait()
	require.Len(t, keys, 50)
	require.Equal(t, 1, s.openings())
	a, b := <-keys, <-keys
	require.Equal(t, a, b)
	clear(a)
	require.NotEqual(t, zero, b, "no two callers share a slice")
}

// Run with -race: keys are dropped while reads and writes run with them.
func TestSpaceKey_DroppedWhileInUse(t *testing.T) {
	s := newKeyService()
	k, clk := newKeys(s)
	sealedKey := made(t, k, prefix)
	stop := make(chan struct{})
	var drop, use sync.WaitGroup
	drop.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				clk.Add(301 * time.Second)
				k.Sweep()
			}
		}
	})
	plain := pattern(mib + 3)
	for range 4 {
		use.Go(func() {
			for range 10 {
				key, err := k.Open(context.Background(), prefix, sealedKey)
				if err != nil {
					t.Error(err)
					return
				}
				writing := Encrypt(key, prefix+"x", bytes.NewReader(plain))
				clear(key) // a reader needs the space key only while it is made
				object, err := io.ReadAll(writing)
				if err != nil {
					t.Error(err)
					return
				}
				key, err = k.Open(context.Background(), prefix, sealedKey)
				if err != nil {
					t.Error(err)
					return
				}
				got, err := io.ReadAll(Decrypt(key, prefix+"x", bytes.NewReader(object)))
				clear(key)
				if err != nil || !bytes.Equal(got, plain) {
					t.Error("what was written under a dropped key does not read")
					return
				}
			}
		})
	}
	use.Wait()
	close(stop)
	drop.Wait()
}

func TestSpaceKey_UnavailableAndUnopenable_AreNotTheSame(t *testing.T) {
	var log bytes.Buffer
	logx.Setup(&log, "", false)
	defer logx.Setup(os.Stdout, "", false)
	s := newKeyService()
	k, _ := newKeys(s)
	at := "tnt_00000000000000000000000001/muninn/u/usr_00000000000000000000000002/"
	sealedKey := made(t, k, at)

	s.down = true
	_, err := k.Open(t.Context(), at, sealedKey)
	require.True(t, errs.Is(err, "key_service_unavailable"))
	require.NotErrorIs(t, err, ErrSpaceKey)
	_, err = k.Make(t.Context(), at)
	require.True(t, errs.Is(err, "key_service_unavailable"))
	require.Zero(t, holds(k), "a failure is not kept")

	s.down = false
	_, err = k.Open(t.Context(), at, "fake:changed")
	require.ErrorIs(t, err, ErrSpaceKey)
	require.False(t, errs.Is(err, "key_service_unavailable"))
	require.True(t, errs.Is(err, "internal_error"))
	require.Contains(t, log.String(), `"muninn.space.key_unopenable"`)
	require.Contains(t, log.String(), "usr_00000000000000000000000002")

	// A value that opens but is no key of a space.
	short, err := s.Seal(t.Context(), TransitKey, []byte("short"), at)
	require.NoError(t, err)
	_, err = k.Open(t.Context(), at, short)
	require.ErrorIs(t, err, ErrSpaceKey)
	require.NotContains(t, err.Error(), "short")

	key, err := k.Open(t.Context(), at, sealedKey)
	require.NoError(t, err)
	testkit.AssertNoSecrets(t, log.Bytes(), string(key), hex.EncodeToString(key), base64.StdEncoding.EncodeToString(key),
		sealedKey)
	require.False(t, strings.Contains(fmt.Sprint(errors.Unwrap(err)), sealedKey))
}
