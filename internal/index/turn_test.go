package index

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// Where the memory is shared, a look runs only with the turn, and gives it back.
func TestWorker_Turn(t *testing.T) {
	ran, left := 0, 0
	look := func(context.Context) error { ran++; return nil }
	w := &Worker{Turn: func(context.Context) (func(), error) { return func() { left++ }, nil }}
	w.inTurn(t.Context(), look)
	require.Equal(t, []int{1, 1}, []int{ran, left})

	w.Turn = func(context.Context) (func(), error) { return nil, errors.New("stopped") }
	w.inTurn(t.Context(), look)
	require.Equal(t, 1, ran)
}
