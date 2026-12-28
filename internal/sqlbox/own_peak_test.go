//go:build machine && !race

// The highest memory of a process depends on the machine, so no required check holds this: the report does
// (.github/workflows/report.yml). The race detector holds many times the memory of the program, so it is measured
// without it.

package sqlbox

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const ownChild = "SQLBOX_TEST_OWN_PEAK"

// What a scan and a fill are said to take is no less than what they do take, each in a process of its own.
func TestOwnNeed_IsEnough(t *testing.T) {
	if what := os.Getenv(ownChild); what != "" {
		ownPeak(t, what)
		return
	}
	for _, what := range []string{"fill", "scan"} {
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOwnNeed_IsEnough$", "-test.v")
		c.Env = append(os.Environ(), ownChild+"="+what)
		out, err := c.CombinedOutput()
		require.NoError(t, err, "%.3000s", out)
		var took, may, size int64
		for line := range strings.Lines(string(out)) {
			_, _ = fmt.Sscanf(line, "peak %d of %d, file %d", &took, &may, &size)
		}
		t.Logf("%s: %d MB of %d MB, the file %d MB", what, took>>20, may>>20, size>>20)
		require.Positive(t, took)
		require.LessOrEqual(t, took, may)
	}
}

func ownPeak(t *testing.T, what string) {
	const n, size = 5000, 4 * 1536
	f := New()
	defer f.Close()
	most, row := int64(n*(size+(10<<10))), make([]byte, size)
	before, may := peak(t), FillNeed(most)
	d, err := OpenFill(t.Context(), f, most)
	require.NoError(t, err)
	require.NoError(t, d.Fill(t.Context(), vectorTable, "INSERT INTO item VALUES (?, ?)", func(yield func([]any) bool) {
		for i := range n {
			if !yield([]any{fmt.Sprintf("id %d", i), row}) {
				return
			}
		}
	}))
	d.Close()
	if what == "scan" {
		before, may = peak(t)-f.Size(), ScanNeed(f.Size())
		for range 20 {
			d, err := OpenScan(t.Context(), f)
			require.NoError(t, err)
			require.NoError(t, d.Each(t.Context(), Stmt{"SELECT rowid, vec_cosine(vector, ?) FROM item", []any{row}}, func(Row) bool { return true }))
			d.Close()
		}
	}
	fmt.Printf("peak %d of %d, file %d\n", peak(t)-before, may, f.Size())
}
