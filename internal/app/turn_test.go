package app

import (
	"context"
	"testing"
	"time"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/stretchr/testify/require"
)

// A table of a template waits while the other work has the memory, not for long, and one that never fits is refused.
func TestTurn(t *testing.T) {
	one := make(turn, 1)
	room := one.room(func() int64 { return 100 }, 50*time.Millisecond)
	leave, err := one.take(t.Context())
	require.NoError(t, err)
	v := room()
	var e *errs.Error
	require.ErrorAs(t, v.Take(t.Context(), 10, 0), &e)
	require.Equal(t, "busy", e.Details["reason"])
	stopped, stop := context.WithCancel(t.Context())
	stop()
	require.ErrorIs(t, v.Take(stopped, 10, 0), context.Canceled)
	leave()

	// The turn is held for as long as a file of the version is, and the next step does not wait for it.
	require.NoError(t, v.Take(t.Context(), 100, 0))
	v.Keep(4)
	require.NoError(t, v.Take(t.Context(), 90, 4))
	require.ErrorAs(t, room().Take(t.Context(), 10, 0), &e)
	require.Equal(t, "busy", e.Details["reason"])
	require.ErrorAs(t, v.Take(t.Context(), 97, 4), &e)
	require.Equal(t, "never_fits", e.Details["reason"])
	v.Keep(0)
	v.Keep(0) // the turn is given back once
	leave, err = one.take(t.Context())
	require.NoError(t, err)
	leave()
}
