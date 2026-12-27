package sqlbox

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Cut off at any moment, in SQLite, in a function of ours or while a file is read or written: the process lives, the
// caller hears of the time, and nothing is kept.
func TestCut_AtAnyMoment(t *testing.T) {
	was := grace
	grace = 0
	defer func() { grace = was }()
	f := made(t, "CREATE TABLE t(a INTEGER PRIMARY KEY, b, c_ref)", "CREATE INDEX i ON t(b)", "CREATE VIRTUAL TABLE n USING fts5(x)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000) INSERT INTO t SELECT i, hex(randomblob(200)), i FROM n",
		"INSERT INTO n SELECT b || ' a b c' FROM t")
	reads := []string{
		"SELECT * FROM t x, t y ORDER BY x.b, y.b", "SELECT group_concat(b) FROM t", "SELECT rank FROM n WHERE n MATCH 'a OR b OR c' ORDER BY rank",
		"SELECT replace(b, 'A', 'BB'), instr(b, 'FFFF'), trim(b, 'ABCDEF') FROM t, (SELECT 1 UNION SELECT 2)", "SELECT count(*) FROM t WHERE b LIKE '%A%B%C%' OR b GLOB '*[A-F]*9*'",
		"SELECT json_group_array(b) FROM t", "SELECT randomblob(1000), random() FROM t",
	}
	before := blocks.Load()
	var cut, other atomic.Int64
	var all sync.WaitGroup
	stop := make(chan struct{})
	all.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	})
	var work sync.WaitGroup
	for n := range 6 {
		work.Go(func() {
			r := rand.New(rand.NewPCG(uint64(n), 7))
			for i := range 200 {
				g, err := Load(f.Reader(), f.Size())
				if err != nil {
					t.Error(err)
					return
				}
				ctx, end := Within(t.Context(), time.Duration(r.IntN(20_000))*time.Microsecond)
				if i%2 == 0 {
					err = readOnce(ctx, g, reads[r.IntN(len(reads))])
				} else {
					err = writeOnce(ctx, g)
				}
				end()
				g.Close()
				switch {
				case err == nil, reason(err) == TooLong, reason(err) == Stopped: // it asked for too much before
					other.Add(1)
				case reason(err) == "sql_timeout":
					cut.Add(1)
				default:
					t.Errorf("%v %s", err, reason(err))
				}
			}
		})
	}
	work.Wait()
	close(stop)
	all.Wait()
	t.Logf("%d ended by their time, %d answered", cut.Load(), other.Load())
	require.Greater(t, cut.Load(), int64(300))
	require.Equal(t, before, blocks.Load())
	rows(t, f, "[[3000]]", "SELECT count(*) FROM t")
}

// Not before SQLite has its random bytes, which it has by the first look at the file; and not after the watch.
func TestCut_OnlyWhileItMay(t *testing.T) {
	mem, err := unix.Mmap(-1, 0, 1<<16, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	require.NoError(t, err)
	b := &block{mem: mem}
	blocks.Add(1)
	defer func() { require.NoError(t, b.free()) }()
	end := b.watch(t.Context())
	b.take()
	require.False(t, end(), "before the random bytes")
	b.seeded()
	b.take()
	require.False(t, b.cut, "nothing is watched")
	end = b.watch(t.Context())
	b.take()
	require.True(t, end())

	d, err := OpenRead(t.Context(), made(t, "CREATE TABLE t(a)"))
	require.NoError(t, err)
	defer d.Close()
	require.True(t, d.block.seed)
}

// What never looks at the time is stopped from outside. This does what SQLite does in one long step, it reads its block
// again and again, but it comes to an end by itself: without the stop the test fails, and does not hang.
func TestCut_WhatNeverLooks(t *testing.T) {
	was := grace
	grace = 0
	defer func() { grace = was }()
	d, err := OpenRead(t.Context(), made(t, "CREATE TABLE t(a)"))
	require.NoError(t, err)
	defer d.Close()
	const most = 50_000_000
	ctx, end := context.WithCancel(t.Context())
	defer end()
	looks, sum := 0, 0
	err = d.careful(ctx, func() error {
		end()
		for looks < most {
			sum += int(d.block.mem[0])
			looks++
			runtime.Gosched() // the one that stops it has its turn, however few processors there are
		}
		return nil
	})
	require.Less(t, looks, most, "nothing stopped it")
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, d.broken, "the connection is not used again")
	t.Logf("stopped after %d looks", looks)
}

func readOnce(ctx context.Context, f *File, sql string) error {
	d, err := OpenRead(ctx, f)
	if err != nil {
		return err
	}
	defer d.Close()
	a, err := d.Query(ctx, Stmt{SQL: sql})
	if err == nil {
		a.Rows.Close()
	}
	return err
}

func writeOnce(ctx context.Context, f *File) error {
	d, err := OpenWrite(ctx, f, 64*megabyte)
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := d.Exec(ctx, []Stmt{{SQL: "UPDATE t SET b = b || ?", Params: []any{strings.Repeat("x", 1000)}}, {SQL: "INSERT INTO n SELECT b FROM t"},
		{SQL: "DELETE FROM t WHERE a > 10"}}); err != nil {
		return err
	}
	if _, err := d.Refs(ctx, 100, func(string) bool { return true }); err != nil {
		return err
	}
	_, err = d.Schema(ctx)
	return err
}

// Every end of a connection gives its block back: an answer, a mistake, a refusal, too much memory, the time, and a
// file that is damaged.
func TestBlocks_AllGivenBack(t *testing.T) {
	before := blocks.Load()
	f := made(t, "CREATE TABLE t(a)")
	whole := make([]byte, f.Size())
	_, err := f.Reader().Read(whole)
	require.NoError(t, err)
	copy(whole[40:], "nothing of any use")
	bad, err := Load(strings.NewReader(string(whole)), int64(len(whole)))
	require.NoError(t, err)
	defer bad.Close()
	for _, c := range []struct {
		f         *File
		sql, want string
	}{
		{f, "SELECT 1", ""}, {f, "SELECT nothing", Wrong}, {f, "ATTACH 'a' AS b", NotAllowed},
		{f, "SELECT 1 GROUP BY " + strings.TrimSuffix(strings.Repeat("randomblob(900000), ", 20), ", "), Stopped},
		{f, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n", "sql_timeout"},
		{bad, "SELECT * FROM t", Damaged},
	} {
		given := time.Hour
		if c.want == "sql_timeout" {
			given = 100 * time.Millisecond
		}
		_, err := askIn(t, c.f, given, c.sql)
		got := ""
		if err != nil {
			got = reason(err)
		}
		require.Equal(t, c.want, got, fmt.Sprintf("%.40s", c.sql))
		require.Equal(t, before, blocks.Load(), fmt.Sprintf("%.40s", c.sql))
	}
}
