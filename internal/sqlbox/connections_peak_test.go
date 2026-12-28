//go:build machine && !race

package sqlbox

import (
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Every end of a connection gives back all that it held.
func TestConnections_GiveMemoryBack(t *testing.T) {
	f := made(t, "CREATE TABLE t(a UNIQUE)", "INSERT INTO t VALUES (1)")
	start := resident(t)
	many := strings.TrimSuffix(strings.Repeat("randomblob(900000), ", 20), ", ")
	for i := range 300 {
		for sql, want := range map[string]string{"SELECT 1 GROUP BY " + many: Stopped, "SELECT nothing": Wrong, "SELECT a FROM t": ""} {
			if _, err := ask(t, f, sql); want != "" && reason(err) != want || want == "" && err != nil {
				t.Fatalf("%.40s: %v", sql, err)
			}
		}
		if i%10 == 0 {
			_, err := askIn(t, f, 10*time.Millisecond, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n")
			require.Equal(t, "sql_timeout", reason(err))
		}
	}
	grown := resident(t) - start
	t.Logf("%d MB more", grown>>20)
	require.Less(t, grown, int64(200<<20), "one connection takes at most %d MB", ReadNeed(f.Size())>>20)
}

// resident is the memory that this process holds now, without what the garbage collector can give back.
func resident(t *testing.T) int64 {
	t.Helper()
	debug.FreeOSMemory()
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	require.NoError(t, err)
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	require.NoError(t, err)
	return n << 10
}
