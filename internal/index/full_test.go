package index

import (
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/search"
	"github.com/iRavenIO/odin/pkg/testkit"
	"github.com/stretchr/testify/require"
)

// An index that is too large is marked by the daily walk too: after the cache was emptied nothing else would say it.
func TestWalk_MarksAFullIndexAfterTheCacheWasEmptied(t *testing.T) {
	w := newWorld(t)
	w.commit(w.owner, put("a.md", []byte("# A\n"+strings.Repeat("word ", 2000))))
	worker := w.copyOf()
	for w.follow(worker); w.index(w.owner).pending > 0; {
		w.follow(worker)
	}
	w.commit(w.owner, put("b.md", []byte("# B\nshort")))
	w.fileBytes = 4 << 10
	w.cache = scripts{testkit.Cache(w.clock)}
	_ = w.copyOf().Walk(t.Context()) // it tells the size, which the mark says too
	_, marked, err := w.cache.Get(t.Context(), search.FullKey(w.owner))
	require.NoError(t, err)
	require.True(t, marked)
}
