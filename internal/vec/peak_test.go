//go:build !race

// The race detector holds many times the memory of the program, so this is measured without it.

package vec

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/stretchr/testify/require"
)

const peakChild = "VEC_TEST_PEAK"

// peak is the most memory that this process has held, in bytes.
func peak(t testing.TB) int64 {
	var u syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &u))
	if runtime.GOOS == "darwin" {
		return u.Maxrss
	}
	return u.Maxrss << 10
}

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

// What a search is said to take is no less than what it takes, in a process of its own.
func TestMemory_IsEnough(t *testing.T) {
	if os.Getenv(peakChild) == "" {
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMemory_IsEnough$", "-test.v")
		c.Env = append(os.Environ(), peakChild+"=1")
		out, err := c.CombinedOutput()
		require.NoError(t, err, "%.3000s", out)
		var took, may, size int64
		for line := range strings.Lines(string(out)) {
			_, _ = fmt.Sscanf(line, "peak %d of %d, files %d", &took, &may, &size)
		}
		t.Logf("%d MB of %d MB, the files %d MB", took>>20, may>>20, size>>20)
		require.Positive(t, took)
		require.LessOrEqual(t, took, may)
		return
	}
	s := newShelf(t)
	random(t, s, 10_000, 1536)
	before := peak(t)
	set := s.ready("a")
	set.Width = set.WidthWithin(224 << 20)
	require.Greater(t, set.Width, 1)
	may := set.Memory(set.Width) + AnswerNeed(100, set.Width)
	for range 10 {
		set := s.ready("a")
		set.Width = atOnce
		s.cache.Forget()
		_, err := set.Nearest(t.Context(), make([]byte, 4*1536), 100, nil)
		require.NoError(t, err)
	}
	fmt.Printf("peak %d of %d, files %d\n", peak(t)-before, may, set.Folder.Bytes())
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
