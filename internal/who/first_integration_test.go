//go:build integration

package who

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/who/whotest"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/credential"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

func TestFirstUse_MakesSpaceOnce_UnderRace(t *testing.T) {
	stack := testkit.Stack(t)
	s, err := sealer.OpenWithTokenFile(stack.Var("ODIN_KEYSERVICE_URL"), stack.KeyServiceTokenFile(), stack.Name())
	require.NoError(t, err)
	store, c := stack.Blob("muninn"), stack.Cache()
	u := ids.New("usr")
	list := func() []string {
		page, err := store.List(context.Background(), "", "")
		require.NoError(t, err)
		var out []string
		for _, o := range page {
			out = append(out, o.Key)
		}
		return out
	}
	t.Cleanup(func() {
		for _, k := range list() {
			require.NoError(t, store.Delete(context.Background(), k))
		}
		require.NoError(t, c.Del(context.Background(), cache.Key("heimdall", "user", u)))
	})
	// As Heimdall publishes the user, read the way a service reads it.
	require.NoError(t, c.Set(t.Context(), cache.Key("heimdall", "user", u), `{"v":1}`, time.Minute))
	published := credential.NewVerifier(credential.Config{BaseURL: "http://unused", Tenant: stack.Tenant}, c, clock.System{})
	for _, conditional := range []bool{true, false} {
		gates := make([]*Gate, 8)
		for i := range gates {
			holder := func() *seal.Keys {
				return seal.NewKeys(s, clock.System{}, func() time.Duration { return time.Minute })
			}
			say := func() bool { return conditional }
			lock := (&space.CacheLock{Cache: c, Clock: clock.System{}}).Take
			gates[i] = &Gate{
				Spaces: &space.Spaces{Objects: store, Cache: c, Keys: holder(), Clock: clock.System{}, Conditional: say,
					CacheBytes: func() int64 { return 1 << 30 }, Hold: func() time.Duration { return time.Minute },
					Limits: func(bool) space.Limits { return space.Limits{SpaceBytes: 1 << 30, FileBytes: 1 << 20} }},
				Creator: &space.Creator{Objects: store, Keys: holder(), Clock: clock.System{}, Conditional: say, Lock: lock},
				Users:   published, Clock: clock.System{}, Queue: testkit.Queue(stack.Tenant, testkit.Clock(time.Now())), Tenant: stack.Tenant, MembersAccess: func() string { return "logged" },
				Templates: &whotest.Templates{}, Deleted: whotest.NobodyDeleted{},
			}
		}
		for _, k := range list() {
			require.NoError(t, store.Delete(t.Context(), k))
		}
		var wg sync.WaitGroup
		for range 5 {
			for _, g := range gates {
				wg.Go(func() {
					if _, err := g.Resolve(context.Background(), signedIn(u), "me", true); err != nil {
						t.Error(err)
					}
				})
			}
		}
		wg.Wait()
		require.Equal(t, []string{"u/" + u + "/space"}, list())
		// Every copy holds the key of the one header that is there.
		for _, g := range gates {
			a, err := g.Resolve(t.Context(), signedIn(u), "me", true)
			require.NoError(t, err)
			_, err = a.Numbers(t.Context())
			require.NoError(t, err)
		}
	}
}
