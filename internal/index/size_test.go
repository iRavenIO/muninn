package index

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/embed/embedtest"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/stretchr/testify/require"
)

// How large the index of a space with 10,000 notes is, with vectors of 1,536 numbers. Without MUNINN_MEASURE it is 200
// notes, so that it still works when it is needed. The figures are in docs/measurements.md.
func TestIndexSize_On10000Notes(t *testing.T) {
	notes := 200
	if os.Getenv("MUNINN_MEASURE") != "" {
		notes = 10_000
	}
	w := newWorld(t)
	h := embedtest.New(t)
	h.Dimension = 1536
	w.embed = h.Client()
	r := rand.New(rand.NewPCG(11, 1))
	var plain int64
	for from := 0; from < notes; from += 100 {
		var all []space.Change
		for n := from; n < from+100; n++ {
			var b strings.Builder
			fmt.Fprintf(&b, "# Note %d\n", n)
			for range 150 + r.IntN(150) { // about a page
				fmt.Fprintf(&b, "word%d ", int(5000*r.Float64()*r.Float64()))
			}
			plain += int64(b.Len())
			all = append(all, put(fmt.Sprintf("n/%d.md", n), []byte(b.String())))
		}
		w.commit(w.owner, all...)
	}
	to := w.copyOf()
	for w.follow(to); w.index(w.owner).pending > 0; {
		w.follow(to)
	}
	got, st := w.index(w.owner), w.state(w.owner)
	require.Len(t, got.pieces, notes)
	file := st.At(domain.SearchFile)
	var vectors int64
	for _, f := range vec.FolderAt(st, domain.SearchCollection).Files() {
		vectors += f.Versions[len(f.Versions)-1].Size
	}
	words := file.Versions[len(file.Versions)-1].Size
	t.Logf("%d notes, %d bytes of text: words %d bytes, vectors %d bytes", notes, plain, words, vectors)
	require.Less(t, words, 6*plain+1<<20)
	require.Less(t, vectors, int64(notes)*2*4*1536+1<<20)
}
