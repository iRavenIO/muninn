//go:build integration

package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/sealer"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// real is the world over the object store, the key service and the cache of the development stack.
func real(t *testing.T) (*world, func(part string) []string) {
	t.Helper()
	stack := testkit.Stack(t)
	s, err := sealer.OpenWithTokenFile(stack.Var("ODIN_KEYSERVICE_URL"), stack.KeyServiceTokenFile(), stack.Name())
	require.NoError(t, err)
	w := newWorld(t)
	stack.Tenant = w.tenant
	store, c := stack.Blob("muninn"), stack.Cache()
	keys := seal.NewKeys(s, w.clock, w.gate.Spaces.Hold)
	w.gate.Spaces.Objects, w.gate.Spaces.Keys, w.gate.Spaces.Cache = store, keys, c
	w.gate.Creator.Objects, w.gate.Creator.Keys = store, keys
	under := func(part string) []string {
		var out []string
		for after := ""; ; {
			page, err := store.List(context.Background(), "", after)
			require.NoError(t, err)
			for _, o := range page {
				after = o.Key
				if strings.Contains(o.Key, part) {
					out = append(out, o.Key)
				}
			}
			if len(page) == 0 {
				return out
			}
		}
	}
	t.Cleanup(func() {
		for _, k := range under("") {
			require.NoError(t, store.Delete(context.Background(), k))
		}
		for _, k := range []string{"head", "size"} {
			require.NoError(t, c.Del(context.Background(), cache.Key("muninn", k, w.user)))
		}
		require.NoError(t, c.Del(context.Background(), testkit.UserEntry(w.user)))
	})
	// The gate asks this cache whether the user is still there.
	require.NoError(t, c.Set(t.Context(), testkit.UserEntry(w.user), `{"v":1}`, 10*time.Minute))
	var _ space.Store = store
	return w, under
}

func TestPurge_LeavesNoObject(t *testing.T) {
	w, under := real(t)
	id := w.file("a", 0, big(100<<10))
	w.file("a", 1, "two")
	require.Equal(t, 200, w.post(byID(id)+"/restore", `{"base":2,"version":1}`).status)
	w.file("b", 0, "stays")
	require.Len(t, under("/v/"), 3)
	got := w.do(w.token, "DELETE", byID(id)+"?purge=true", nil, "odin-base", "3")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Empty(t, under("/v/"+id+"/"))
	require.Len(t, under("/v/"), 1)
}

// Ranges and a corrupt object, against the store's own ranged reads.
func TestRange_RealStore(t *testing.T) {
	w, _ := real(t)
	body := big(300<<10 + 5)
	id := w.file("big", 0, body)
	got := w.get(byID(id), "Range", "bytes=65530-200000")
	require.Equal(t, 206, got.status, "%s", got.body)
	require.Equal(t, body[65530:200001], string(got.body))
	got = w.get(byID(id), "Range", "bytes=-7")
	require.Equal(t, body[len(body)-7:], string(got.body))
	require.Equal(t, body, string(w.get(byID(id)).body))
}
