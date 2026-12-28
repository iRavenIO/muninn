package app

import (
	"context"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// In a container the memory of the sockets counts too, and the kernel lets the buffers of a fast sender grow to some MB
// each. So the connections to the object store have buffers of a fixed size, and are of a fixed number.
const (
	objectConnections = 16
	objectBuffer      = 256 << 10
	// socketMemory is what they take at most: the kernel keeps twice the size that is asked, each way.
	socketMemory = objectConnections * 2 * 2 * objectBuffer
)

// boundedDial makes connections with fixed buffers, at most objectConnections of them at once: one more waits until
// another is closed.
func boundedDial() func(ctx context.Context, network, address string) (net.Conn, error) {
	free := make(chan struct{}, objectConnections)
	dialer := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second,
		// Before the connection is made: the window that is offered follows the buffer.
		Control: func(_, _ string, c syscall.RawConn) error {
			var failed error
			err := c.Control(func(fd uintptr) {
				for _, option := range []int{syscall.SO_RCVBUF, syscall.SO_SNDBUF} {
					if e := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, option, objectBuffer); e != nil {
						failed = e
					}
				}
			})
			if err != nil {
				return err
			}
			return failed
		}}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		select {
		case free <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			<-free
			return nil, err
		}
		return &counted{Conn: c, end: sync.OnceFunc(func() { <-free })}, nil
	}
}

type counted struct {
	net.Conn
	end func()
}

func (c *counted) Close() error {
	defer c.end()
	return c.Conn.Close()
}

// proxied says that the environment names a proxy. A dialer of our own would pass it by, so then there is none.
func proxied() bool {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}
