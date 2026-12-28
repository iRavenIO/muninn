//go:build machine && !race

// The highest memory of a process depends on the machine, so no required check holds this: the report does
// (.github/workflows/report.yml). The race detector holds many times the memory of the program, so it is measured
// without it.

package data

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/vec"
	"github.com/stretchr/testify/require"
)

const uploadChild = "DATA_TEST_UPLOAD_PEAK"

// peak is the most memory this process has held. On Linux getrusage also counts what the parent held before it started this
// one, so the number comes from the kernel's own page of the process.
func peak(t *testing.T) int64 {
	if runtime.GOOS == "linux" {
		status, err := os.ReadFile("/proc/self/status")
		require.NoError(t, err)
		for line := range strings.Lines(string(status)) {
			var kib int64
			if n, _ := fmt.Sscanf(line, "VmHWM: %d kB", &kib); n == 1 {
				return kib << 10
			}
		}
		require.Fail(t, "no VmHWM in /proc/self/status")
	}
	var u syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &u))
	return u.Maxrss
}

// What an upload is said to take beside its body is no less than what it takes, for the two bodies that become the
// largest: the most numbers in the fewest characters, and the longest texts. Each is in a process of its own.
func TestUploadNeed_IsEnough(t *testing.T) {
	kind := os.Getenv(uploadChild)
	if kind == "" {
		for _, kind := range []string{"numbers", "texts"} {
			c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUploadNeed_IsEnough$", "-test.v")
			c.Env = append(os.Environ(), uploadChild+"="+kind)
			out, err := c.CombinedOutput()
			require.NoError(t, err, "%.3000s", out)
			var took, may, size int64
			for line := range strings.Lines(string(out)) {
				_, _ = fmt.Sscanf(line, "peak %d of %d, body %d", &took, &may, &size)
			}
			t.Logf("%s: %d MB of %d MB, the body %d MB", kind, took>>20, may>>20, size>>20)
			require.Positive(t, took)
			require.LessOrEqual(t, took, may)
		}
		return
	}
	dimension, text := domain.MaxDimension, ""
	if kind == "texts" {
		dimension, text = 1, strings.Repeat("a", vec.MaxText)
	}
	one := `","vector":[1` + strings.Repeat(",1", dimension-1) + `],"text":"` + text + `"}`
	var b strings.Builder
	b.Grow(maxItems * (len(one) + 20))
	b.WriteString(`{"items":[`)
	for n := range maxItems {
		if n > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"%d%s`, n, one)
	}
	b.WriteString("]}")
	body := []byte(b.String())
	before := peak(t)
	for range 3 {
		var list []vec.Item
		require.NoError(t, decode(body, map[string]field{"items": itemList(&list, dimension, false)}))
		f, err := vec.Build(t.Context(), list, nil)
		require.NoError(t, err)
		f.Close()
		runtime.GC()
	}
	fmt.Printf("peak %d of %d, body %d\n", peak(t)-before, uploadNeed(len(body)), len(body))
}
