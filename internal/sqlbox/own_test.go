package sqlbox

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const vectorTable = "CREATE TABLE item (id TEXT PRIMARY KEY, vector BLOB)"

// filled is a file with n rows of a vector of size bytes.
func filled(t testing.TB, n, size int) *File {
	t.Helper()
	f := New()
	t.Cleanup(f.Close)
	d, err := OpenFill(t.Context(), f, int64(n)*int64(size+(16<<10))+megabyte)
	require.NoError(t, err)
	defer d.Close()
	require.NoError(t, d.Fill(t.Context(), vectorTable, "INSERT INTO item VALUES (?, ?)", func(yield func([]any) bool) {
		for i := range n {
			if !yield([]any{fmt.Sprintf("id %d", i), make([]byte, size)}) {
				return
			}
		}
	}))
	return f
}

func TestFill_AndEach(t *testing.T) {
	f := New()
	defer f.Close()
	d, err := OpenFill(t.Context(), f, megabyte)
	require.NoError(t, err)
	one, err := Vector([]float32{3, 4}, 2)
	require.NoError(t, err)
	rows := func(all ...[]any) iter.Seq[[]any] {
		return func(yield func([]any) bool) {
			for _, r := range all {
				if !yield(r) {
					return
				}
			}
		}
	}
	require.NoError(t, d.Fill(t.Context(), vectorTable, "INSERT INTO item VALUES (?, ?)", rows([]any{"a", one}, []any{"b", nil})))
	d.Close()

	d, err = OpenScan(t.Context(), f)
	require.NoError(t, err)
	origin, err := Vector([]float32{0, 0}, 2)
	require.NoError(t, err)
	var got []string
	require.NoError(t, d.Each(t.Context(), Stmt{"SELECT rowid, id, vector IS NULL, vec_l2(vector, ?1) FROM item WHERE vector IS NOT NULL OR ?1 IS NULL", []any{origin}}, func(r Row) bool {
		got = append(got, fmt.Sprintf("%d %s %d %g", r.Int(0), r.Bytes(1), r.Int(2), r.Float(3)))
		return true
	}))
	require.Equal(t, []string{"1 a 0 5"}, got)
	seen := 0
	require.NoError(t, d.Each(t.Context(), Stmt{SQL: "SELECT vector FROM item ORDER BY rowid DESC"}, func(r Row) bool {
		seen++
		require.True(t, r.Null(0))
		require.Nil(t, r.Bytes(0))
		return false
	}))
	require.Equal(t, 1, seen, "the rows end when the caller has enough")
	// It is for reading, and it stops with its time.
	require.Error(t, d.Each(t.Context(), Stmt{SQL: "DELETE FROM item"}, func(Row) bool { return true }))
	d.Close()
	gone, stop := context.WithCancel(t.Context())
	stop()
	_, err = OpenScan(gone, f)
	require.ErrorIs(t, err, context.Canceled)
}

func TestFill_Refused(t *testing.T) {
	fill := func(most int64, rows ...[]any) error {
		f := New()
		defer f.Close()
		d, err := OpenFill(t.Context(), f, most)
		require.NoError(t, err)
		defer d.Close()
		return d.Fill(t.Context(), vectorTable, "INSERT INTO item VALUES (?, ?)", func(yield func([]any) bool) {
			for _, r := range rows {
				if !yield(r) {
					return
				}
			}
		})
	}
	require.NoError(t, fill(megabyte, []any{"a", nil}))
	require.Equal(t, "constraint", reason(fill(megabyte, []any{"a", nil}, []any{"a", nil})))
	require.Equal(t, "params", reason(fill(megabyte, []any{"a"})))
	require.Equal(t, "file_too_large", reason(fill(100<<10, []any{"a", make([]byte, 200<<10)})))
}

// A caller of Each that panics does not end the process, and the connection is thrown away.
func TestEach_APanicIsCaught(t *testing.T) {
	f := filled(t, 3, 8)
	before := blocks.Load()
	d, err := OpenScan(t.Context(), f)
	require.NoError(t, err)
	require.Equal(t, "stopped", reason(d.Each(t.Context(), Stmt{SQL: "SELECT id FROM item"}, func(Row) bool { panic(errors.New("a fault")) })))
	d.Close()
	require.Equal(t, before, blocks.Load())
}

func BenchmarkNearest(b *testing.B) {
	for _, size := range []int{768, 1536} {
		f := filled(b, 5000, 4*size)
		to := make([]byte, 4*size)
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			for b.Loop() {
				ctx, stop := Within(context.Background(), time.Minute)
				d, err := OpenScan(ctx, f)
				require.NoError(b, err)
				require.NoError(b, d.Each(ctx, Stmt{"SELECT rowid, id, vec_cosine(vector, ?) FROM item", []any{to}}, func(Row) bool { return true }))
				d.Close()
				stop()
			}
		})
	}
}
