//go:build integration

package space

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/seal"
	"github.com/iRavenIO/odin/pkg/cache"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// realWorld is one space on the stack's object store, key service and cache.
func realWorld(t *testing.T, conditional bool) (*real, ID, Header, func() *Space) {
	t.Helper()
	r := stack(t)
	c := r.stack.Cache()
	id := r.id(t, "usr")
	t.Cleanup(func() {
		for _, k := range []string{"head", "size", "commit"} {
			require.NoError(t, c.Del(context.Background(), cache.Key("muninn", k, id.owner)))
		}
	})
	lock := (&CacheLock{Cache: c, Clock: clock.System{}}).Take
	queue := testkit.Queue(r.stack.Tenant, testkit.Clock(time.Now()))
	holder := func() *seal.Keys {
		return seal.NewKeys(r.seal, clock.System{}, func() time.Duration { return time.Hour })
	}
	h, err := (&Creator{Objects: r.store, Keys: holder(), Clock: clock.System{}, Conditional: func() bool { return conditional }, Lock: lock}).
		Create(t.Context(), id)
	require.NoError(t, err)
	return r, id, h, func() *Space {
		s := &Spaces{Objects: r.store, Cache: c, Queue: queue, Keys: holder(), Clock: clock.System{},
			Conditional: func() bool { return conditional }, Lock: lock, Limits: func(bool) Limits { return Limits{1 << 30, 64 << 20} },
			CacheBytes: func() int64 { return 1 << 30 }, Hold: func() time.Duration { return time.Hour }}
		return s.Space(id, h)
	}
}

func onStack(t *testing.T, conditional bool) {
	r, id, _, space := realWorld(t, conditional)
	spaces := []*Space{space(), space(), space(), space()}
	all := eight(t, spaces, 4)
	fresh := space()
	st := consistent(t, fresh, spaces, all)
	// Every loser removed what it had uploaded, and nothing else.
	require.ElementsMatch(t, keysUnder(r.keys(t), id.Key("v/")), prefixed(id, st.Objects()))

	n, err := fresh.WriteSnapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, st.Head, n)
	require.Equal(t, st, state(t, space()))
	removed, err := fresh.RemoveOrphans(t.Context())
	require.NoError(t, err)
	require.Zero(t, removed, "nothing is an hour old")

	// A body longer than it was said to be is not stored cut.
	longer := create("longer", "short")
	longer.Body = strings.NewReader("much longer than said")
	_, _, err = fresh.Commit(t.Context(), "user", []Change{longer})
	require.Error(t, err)
	// A body of unknown size beyond what is held in memory.
	big := strings.Repeat("z", bufferBody+5)
	c := create("big", big)
	c.Size = 0
	_, res, err := fresh.Commit(t.Context(), "user", []Change{c})
	require.NoError(t, err)
	o := state(t, fresh).Files[res[0].File].Versions[0].Object
	require.Equal(t, big, content(t, fresh, o))
}

func keysUnder(keys []string, prefix string) []string {
	var out []string
	for _, k := range keys {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func prefixed(id ID, names map[string]bool) []string {
	var out []string
	for n := range names {
		out = append(out, id.Key(n))
	}
	return out
}

func TestProperty_EightWriters(t *testing.T) { onStack(t, true) }

func TestProperty_EightWriters_WithoutConditionalWrites(t *testing.T) { onStack(t, false) }
