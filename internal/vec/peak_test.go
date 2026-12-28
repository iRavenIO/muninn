//go:build machine && !race

// The highest memory of a process depends on the machine, so no required check holds this: the report does
// (.github/workflows/report.yml). The race detector holds many times the memory of the program, so it is measured
// without it.

package vec

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"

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
