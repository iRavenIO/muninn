//go:build !race

package vec

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/stretchr/testify/require"
)

// random is a collection of items with random vectors, in segments of one upload each.
func random(t testing.TB, s *shelf, items, dimension int) {
	r, list := rand.New(rand.NewPCG(1, 2)), make([]Item, 500)
	s.collection("a", dimension)
	for from := 0; from < items; from += len(list) {
		for i := range list {
			v := make([]float32, dimension)
			for j := range v {
				v[j] = r.Float32() - 0.5
			}
			b, err := sqlbox.Vector(v, dimension)
			require.NoError(t, err)
			text := "text"
			list[i] = Item{ID: strconv.Itoa(from + i), Vector: b, Text: &text, Tags: `{"group":` + strconv.Itoa(i%10) + `}`}
		}
		f, err := Build(t.Context(), list, nil)
		require.NoError(t, err)
		b := make([]byte, f.Size())
		_, err = f.Reader().Read(b)
		require.NoError(t, err)
		f.Close()
		s.put(SegmentPath("a", uint64(from/len(list)+1), len(list), 0), b)
	}
}

func BenchmarkNearest(b *testing.B) {
	for _, items := range []int{2_000, 10_000} {
		for _, dimension := range []int{768, 1536} {
			b.Run(fmt.Sprintf("%dx%d", items, dimension), func(b *testing.B) {
				s := newShelf(b)
				random(b, s, items, dimension)
				to := make([]byte, 4*dimension)
				for _, c := range []struct {
					name   string
					cold   bool
					filter Filter
				}{{"warm", false, nil}, {"cold", true, nil}, {"filter", false, Filter{{"group", []byte("3")}}}} {
					b.Run(c.name, func(b *testing.B) {
						for b.Loop() {
							if c.cold {
								s.cache.Forget()
							}
							set := s.ready("a")
							set.Width = set.WidthWithin(224 << 20)
							hits, err := set.Nearest(b.Context(), to, 10, c.filter)
							if err != nil || len(hits) != 10 {
								b.Fatal(len(hits), err)
							}
						}
					})
				}
			})
		}
	}
}
