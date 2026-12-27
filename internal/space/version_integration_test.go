//go:build integration

package space

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/stretchr/testify/require"
)

// Eight copies that open one space behind its template at once make one migration commit, on the real object store and
// cache.
func TestOpen_EightCopies_OneMigrationCommit(t *testing.T) {
	for _, conditional := range []bool{true, false} {
		_, _, _, open := realWorld(t, conditional)
		id, m := ids.New("tpl"), &maker{}
		_, err := Migrate(t.Context(), open(), domain.TemplateRef{ID: id, Version: 1}, steps, m.make)
		require.NoError(t, err)
		before, err := open().State(t.Context())
		require.NoError(t, err)
		var wrote atomic.Int64
		var all sync.WaitGroup
		for range 8 {
			sp := open()
			all.Go(func() {
				done, err := Migrate(t.Context(), sp, domain.TemplateRef{ID: id, Version: 2}, next, (&maker{}).make, appending)
				if err != nil {
					t.Error(err)
				}
				if done {
					wrote.Add(1)
				}
			})
		}
		all.Wait()
		require.EqualValues(t, 1, wrote.Load())
		st, err := open().State(t.Context())
		require.NoError(t, err)
		require.Equal(t, before.Head+1, st.Head)
		require.Equal(t, domain.TemplateRef{ID: id, Version: 2}, st.Template)
		require.Len(t, st.At("data/main.db").Versions, 2)
	}
}
