package sqlbox

import (
	"encoding/binary"
	"errors"
	"math"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/iRavenIO/odin/pkg/errs"
)

// distances are the functions that say how far two vectors are apart: the smaller, the nearer. A vector is its
// numbers as little-endian 32-bit floats.
var distances = map[string]func(a, b []byte) float64{"vec_l2": l2, "vec_cosine": cosine, "vec_dot": dot}

var errVector = errors.New("sqlbox: no vector, or one of another length")

// Vector gives v as it is stored. One of another length than dimension, and a number that is none or endless, is
// refused.
func Vector(v []float32, dimension int) ([]byte, error) {
	if len(v) != dimension || dimension < 1 {
		return nil, errs.New("dimension_mismatch")
	}
	out := make([]byte, 0, 4*len(v))
	for _, f := range v {
		if x := float64(f); math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, errs.New("invalid_request", map[string]any{"field": "vector"})
		}
		out = binary.LittleEndian.AppendUint32(out, math.Float32bits(f))
	}
	return out, nil
}

func addDistances(c *sqlite3.Conn) error {
	for name, f := range distances {
		if err := c.CreateFunction(name, 2, pure, func(ctx sqlite3.Context, a ...sqlite3.Value) {
			if a[0].Type() != sqlite3.BLOB || a[1].Type() != sqlite3.BLOB {
				ctx.ResultError(errVector)
				return
			}
			x, y := a[0].RawBlob(), a[1].RawBlob()
			if len(x) == 0 || len(x)%4 != 0 || len(x) != len(y) {
				ctx.ResultError(errVector)
				return
			}
			// The sums of numbers that are numbers cannot pass a 64-bit float, so a wrong one shows in the answer.
			d := f(x, y)
			if math.IsNaN(d) || math.IsInf(d, 0) {
				ctx.ResultError(errVector)
				return
			}
			ctx.ResultFloat(d)
		}); err != nil {
			return err
		}
	}
	return nil
}

func at(b []byte, i int) float64 {
	return float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))
}

func l2(a, b []byte) float64 {
	var sum float64
	b = b[:len(a)]
	for i := 0; i+4 <= len(a); i += 4 {
		d := at(a, i) - at(b, i)
		sum += d * d
	}
	return math.Sqrt(sum)
}

// dot is the product with its sign turned, so that the smaller is the nearer here too.
func dot(a, b []byte) float64 {
	var sum float64
	b = b[:len(a)]
	for i := 0; i+4 <= len(a); i += 4 {
		sum += at(a, i) * at(b, i)
	}
	return -sum
}

// cosine is 1 less the cosine of the angle. A vector of zeros points nowhere: it is 1 from every other.
func cosine(a, b []byte) float64 {
	var sum, x, y float64
	b = b[:len(a)]
	for i := 0; i+4 <= len(a); i += 4 {
		p, q := at(a, i), at(b, i)
		sum += p * q
		x += p * p
		y += q * q
	}
	if x == 0 || y == 0 {
		return 1 + sum // sum is 0, or no number when one of the two holds none
	}
	return 1 - sum/(math.Sqrt(x)*math.Sqrt(y))
}
