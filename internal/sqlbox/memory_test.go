package sqlbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// A connection that runs out of memory is thrown away and says so; its neighbours feel nothing.
func TestOutOfMemory_AloneAndCaught(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)", "INSERT INTO t VALUES ('secretvalue')")
	b, err := io.ReadAll(f.Reader())
	require.NoError(t, err)
	var all sync.WaitGroup
	for i := range 8 {
		all.Go(func() {
			g, err := Load(bytes.NewReader(b), int64(len(b)))
			if err != nil {
				t.Error(err)
				return
			}
			defer g.Close()
			for range 20 {
				if i%2 == 0 {
					rows(t, g, `[["secretvalue"]]`, "SELECT a FROM t")
					continue
				}
				_, err := ask(t, g, "SELECT "+strings.TrimSuffix(strings.Repeat("randomblob(900000) || 'secretvalue', ", 60), ", "))
				if reason(err) != Stopped || strings.Contains(fmt.Sprintf("%+v", err), "secret") {
					t.Errorf("%v %s", err, reason(err))
				}
			}
		})
	}
	all.Wait()
}

// A fault inside, whatever it is, is one fixed answer, and nothing is asked of the connection again.
func TestPanic_IsCaught(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)")
	d, err := OpenRead(t.Context(), f)
	require.NoError(t, err)
	defer d.Close()
	err = d.careful(context.Background(), func() error { panic("secret " + strconv.Itoa(1)) })
	require.Equal(t, Stopped, reason(err))
	require.NotContains(t, fmt.Sprintf("%+v", err), "secret")
	_, err = d.Query(t.Context(), Stmt{SQL: "SELECT 1"})
	require.Equal(t, Stopped, reason(err))
}

// Many ends: nothing that a connection opened stays.
func TestManyConnections_LeaveNothing(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)")
	for range 20 {
		_, _ = ask(t, f, "SELECT "+strings.TrimSuffix(strings.Repeat("randomblob(900000), ", 60), ", "))
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 100 {
		rows(t, f, "[]", "SELECT a FROM t")
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	require.Less(t, int64(after.HeapAlloc)-int64(before.HeapAlloc), int64(16<<20))
	require.LessOrEqual(t, f.room.used, f.Size()+pieceSize)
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

// In a container the spare pieces stay few also while another file holds pieces.
func TestSpares_KeptFewWhileOthersAreInUse(t *testing.T) {
	var s spares
	held := s.take()
	var many [][]byte
	for range 100 {
		many = append(many, s.take())
	}
	s.most = 10
	s.back(many)
	require.Len(t, s.free, 10)
	s.back([][]byte{held})
	require.Len(t, s.free, 10)
}
