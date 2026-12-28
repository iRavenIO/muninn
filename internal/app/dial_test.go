package app

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBoundedDial_OneMoreWaits(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	dial := boundedDial()
	var open []net.Conn
	defer func() {
		for _, c := range open {
			_ = c.Close()
		}
	}()
	for range objectConnections {
		c, err := dial(t.Context(), "tcp", l.Addr().String())
		require.NoError(t, err)
		open = append(open, c)
	}
	short, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	_, err = dial(short, "tcp", l.Addr().String())
	require.ErrorIs(t, err, context.DeadlineExceeded)

	require.NoError(t, open[0].Close())
	_ = open[0].Close() // twice gives one place back
	c, err := dial(t.Context(), "tcp", l.Addr().String())
	require.NoError(t, err)
	open = append(open, c)
}
