package space

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

func envSeed() uint64 {
	n, _ := strconv.ParseUint(os.Getenv("MUNINN_SEED"), 10, 64)
	return n
}

const writers = 8

// accepted is a write that a writer was told about.
type accepted struct {
	commit  uint64
	file    string
	version int
	body    string
}

// eight runs eight writers. In every round first all of them change one file from the same base, then each changes
// a file of its own. A write that is not answered is sent again with the same key, as a caller does.
func eight(t *testing.T, spaces []*Space, rounds int) []accepted {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	var all []accepted
	send := func(writer int, key string, change func() Change) (uint64, []domain.Result, error) {
		for try := 0; ; try++ {
			n, r, err := spaces[writer%len(spaces)].Commit(ctx, "user", []Change{change()}, Idempotent(key))
			if errs.Is(err, "store_unavailable") || errs.Is(err, "cache_unavailable") {
				if try < 1000 {
					continue
				}
			}
			return n, r, err
		}
	}
	record := func(n uint64, r []domain.Result, body string) {
		mu.Lock()
		defer mu.Unlock()
		all = append(all, accepted{n, r[0].File, r[0].Version, body})
	}
	n, r, err := send(0, "start", func() Change { return create("shared.md", "start") })
	require.NoError(t, err)
	record(n, r, "start")
	shared, base := r[0].File, r[0].Version
	own := make([]string, writers)
	version := make([]int, writers)
	for round := range rounds {
		var wg sync.WaitGroup
		won := make(chan int, writers)
		for i := range writers {
			wg.Go(func() {
				body := fmt.Sprintf("round %d writer %d shared", round, i)
				n, r, err := send(i, fmt.Sprintf("s-%d-%d", round, i), func() Change { return update(shared, base, body) })
				switch {
				case err == nil:
					record(n, r, body)
					won <- r[0].Version
				case !errs.Is(err, "version_conflict"):
					t.Error("shared file:", err)
				}
			})
		}
		wg.Wait()
		require.Len(t, won, 1, "of writes from one base exactly one is accepted, round %d", round)
		base = <-won
		for i := range writers {
			wg.Go(func() {
				body := fmt.Sprintf("round %d writer %d own", round, i)
				n, r, err := send(i, fmt.Sprintf("o-%d-%d", round, i), func() Change {
					if own[i] == "" {
						return create(fmt.Sprintf("own/%d.md", i), body)
					}
					return update(own[i], version[i], body)
				})
				if err != nil {
					t.Error("own file:", err) // writes to different files never conflict
					return
				}
				record(n, r, body)
				own[i], version[i] = r[0].File, r[0].Version
			})
		}
		wg.Wait()
		require.False(t, t.Failed())
	}
	return all
}

// consistent checks what the writers were told against the log, and the log against itself.
func consistent(t *testing.T, fresh *Space, others []*Space, all []accepted) *domain.State {
	t.Helper()
	ctx := t.Context()
	st := state(t, fresh)
	require.Equal(t, uint64(len(all)), st.Head, "one commit for each accepted write, and no other")
	key, err := fresh.key(ctx)
	require.NoError(t, err)
	replayed := domain.NewState()
	for n := uint64(1); n <= st.Head; n++ {
		c, err := fresh.readCommit(ctx, key, n)
		require.NoError(t, err)
		require.NoError(t, replayed.Apply(c))
	}
	require.Equal(t, replayed, st)
	seen := map[uint64]bool{}
	for _, a := range all {
		require.False(t, seen[a.commit], "two writes were told the number %d", a.commit)
		seen[a.commit] = true
		f := st.Files[a.file]
		require.NotNil(t, f)
		v := f.Versions[a.version-1]
		require.Equal(t, a.commit, v.Commit)
		require.Equal(t, sum(a.body), v.SHA256)
	}
	for _, o := range others {
		require.Equal(t, st, state(t, o))
	}
	whole(t, fresh, st)
	return st
}

// faults makes the store fail now and then. A write under the lock never arrives late: that is what the lock
// cannot hold back.
func faults(r *rand.Rand, conditional bool) func(op, key string) fault {
	return func(op, _ string) fault {
		x := r.IntN(100)
		switch {
		case op == "create" && conditional && x < 10:
			return late
		case (op == "create" || op == "put") && x < 20:
			return lost
		case x < 24:
			return broken
		}
		return fine
	}
}

func underFaults(t *testing.T, conditional bool) {
	r := seeded(t)
	for range 3 {
		w := newWorld(t, conditional)
		spaces := []*Space{w.space(), w.space(), w.space(), w.space()}
		w.mem.meet = faults(r, conditional)
		all := eight(t, spaces, 8)
		w.mem.settle()
		fresh := w.space()
		st := consistent(t, fresh, spaces, all)
		// What no version names is gone after an hour, and nothing that one names.
		w.clock.Add(2 * orphanAge)
		_, err := fresh.RemoveOrphans(t.Context())
		require.NoError(t, err)
		require.Len(t, w.mem.under(w.key("v/")), len(st.Objects()))
		whole(t, fresh, st)
	}
}

func TestFaults_EightWriters(t *testing.T) { underFaults(t, true) }

func TestFaults_EightWriters_WithoutConditionalWrites(t *testing.T) { underFaults(t, false) }
