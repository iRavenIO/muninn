package sqlbox

import (
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDistances(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)")
	d, err := OpenScan(t.Context(), f)
	require.NoError(t, err)
	defer d.Close()
	v := func(n ...float32) []byte {
		b, err := Vector(n, len(n))
		require.NoError(t, err)
		return b
	}
	one := func(sql string, params ...any) (string, error) {
		a, err := d.Query(context.Background(), Stmt{sql, params})
		got, err := read(t, a, err)
		return got.Rows, err
	}
	for _, c := range []struct {
		name string
		a, b []byte
		want string
	}{
		{"vec_l2", v(0, 0), v(3, 4), "[[5]]"}, {"vec_l2", v(1, 2), v(1, 2), "[[0]]"},
		{"vec_dot", v(1, 2), v(3, 4), "[[-11]]"},
		{"vec_cosine", v(1, 0), v(0, 5), "[[1]]"}, {"vec_cosine", v(2, 0), v(7, 0), "[[0]]"},
		{"vec_cosine", v(1, 0), v(-3, 0), "[[2]]"}, {"vec_cosine", v(0, 0), v(1, 1), "[[1]]"},
		{"vec_l2", v(math.MaxFloat32), v(-math.MaxFloat32), "[[6.805646932770577e+38]]"},
	} {
		got, err := one("SELECT "+c.name+"(?, ?)", c.a, c.b)
		require.NoError(t, err)
		require.Equal(t, c.want, got, c.name)
	}
	bits := func(x float64) []byte {
		return binary.LittleEndian.AppendUint32(nil, math.Float32bits(float32(x)))
	}
	for name := range distances {
		for _, p := range [][2]any{
			{v(1), v(1, 2)}, {v(1, 2), v(1)}, {[]byte{}, []byte{}}, {[]byte{1}, []byte{1}}, {"aaaa", v(1)}, {nil, v(1)}, {v(1), int64(1)},
			{bits(math.NaN()), v(1)}, {v(1), bits(math.NaN())}, {bits(math.Inf(1)), v(1)}, {v(0), bits(math.Inf(-1))}, {v(0), bits(math.NaN())},
		} {
			got, err := one("SELECT "+name+"(?, ?)", p[0], p[1])
			require.Equal(t, Wrong, reason(err), "%s %v gave %s", name, p, got)
		}
	}
	// Without being asked for they are not there.
	_, err = ask(t, f, "SELECT vec_l2(?, ?)", v(1), v(1))
	require.Equal(t, Wrong, reason(err))
}

func TestVector(t *testing.T) {
	_, err := Vector([]float32{1, 2}, 3)
	require.Equal(t, "dimension_mismatch", reason(err))
	_, err = Vector(nil, 0)
	require.Equal(t, "dimension_mismatch", reason(err))
	for _, x := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err = Vector([]float32{float32(x)}, 1)
		require.Equal(t, "invalid_request", reason(err))
	}
}
