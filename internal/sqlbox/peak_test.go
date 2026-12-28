//go:build machine && !race

// The highest memory of a process depends on the machine, so no required check holds this: the report does
// (.github/workflows/report.yml). The race detector holds many times the memory of the program, so it is measured
// without it.

package sqlbox

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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

const child = "SQLBOX_TEST_PEAK"

// What a connection holds at most, of all that the process holds, is what ReadNeed and WriteNeed say. It is measured
// in a process of its own, where nothing else is.
func TestPeakMemory(t *testing.T) {
	if os.Getenv(child) != "" {
		peakOf(t, os.Getenv(child))
		return
	}
	for _, what := range []string{"read", "write"} {
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPeakMemory$", "-test.v")
		c.Env = append(os.Environ(), child+"="+what)
		out, err := c.CombinedOutput()
		require.NoError(t, err, "%.3000s", out)
		t.Logf("%s", out)
		var took, may int64
		for line := range strings.Lines(string(out)) {
			_, _ = fmt.Sscanf(line, "peak %d of %d", &took, &may)
		}
		t.Logf("%s: %d MB of %d MB", what, took>>20, may>>20)
		require.Positive(t, took)
		require.LessOrEqual(t, took, may)
	}
}

func peakOf(t *testing.T, what string) {
	f := made(t, "CREATE TABLE t(a)", "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 60) INSERT INTO t SELECT randomblob(1000000) FROM n")
	size := f.Size()
	before := peak(t) - size
	may := ReadNeed(size)
	if what == "write" {
		may = WriteNeed(size)
	}
	for range 4 {
		if what == "write" {
			_, err := change(t, f, 64*megabyte, "UPDATE t SET a = randomblob(1000001)", "DELETE FROM t WHERE length(a) < 0")
			require.NoError(t, err, reason(err))
			continue
		}
		for _, sql := range []string{
			"SELECT substr(t.a, 1, 300000) AS x FROM t, t AS u ORDER BY substr(x, 5)", // passes what may be put aside
			"SELECT substr(hex(substr(a, 1, 400000)), 1, 799999) FROM t",
			"SELECT a FROM t ORDER BY length(a) LIMIT 9",
			"WITH RECURSIVE n(i) AS (SELECT 1 UNION SELECT i + 1 FROM n) SELECT count(*) FROM n",
		} {
			ctx, stop := Within(t.Context(), 3*time.Second)
			d, err := OpenRead(ctx, f)
			require.NoError(t, err)
			a, err := d.Query(ctx, Stmt{SQL: sql})
			d.Close()
			stop()
			if err == nil {
				n, err := io.Copy(io.Discard, a.Rows.Reader())
				require.NoError(t, err)
				t.Logf("%d bytes", n)
				a.Rows.Close()
				continue
			}
			t.Log(reason(err))
		}
	}
	if what == "write" {
		// Last: what failed is thrown away.
		_, err := change(t, f, 64*megabyte, "UPDATE t SET a = randomblob(1000000)", "CREATE TABLE z AS SELECT * FROM t")
		require.Equal(t, "file_too_large", reason(err))
	}
	fmt.Printf("peak %d of %d\n", peak(t)-before, may)
}
