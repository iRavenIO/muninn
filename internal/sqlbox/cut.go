package sqlbox

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"golang.org/x/sys/unix"
)

// SQLite looks at the time between its steps, and one step can be long: FTS5 weighs every hit of a row in one. SQLite
// here is Go code that works on one block of memory which the system gave it, and which nothing else is in. Taking
// the right to that block away stops it wherever it is: its next look at the memory is a fault, the fault is a panic
// of its goroutine (debug.SetPanicOnFault), and careful catches that. The connection is then thrown away.

// grace is how long after its time SQLite may still end by itself.
var grace = 250 * time.Millisecond // changed only by a test

// block is the memory of one connection.
type block struct {
	mu  sync.Mutex
	mem []byte
	// watched is that a statement runs that may be cut off; cut is that one was.
	watched, cut bool
	// seed is that SQLite has its random bytes. Before, nothing is cut off: see DB.connect.
	seed bool
}

// blocks is how many connections hold memory now.
var blocks atomic.Int64

// hold finds the block of a connection that was just opened. The binding does not give it out: it is read where it
// lies, and nothing is opened if it is not there as this version of the binding has it.
func (b *block) hold(c *sqlite3.Conn) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("sqlbox: the memory of SQLite was not found")
		}
	}()
	buf := reflect.ValueOf(c).Elem().FieldByName("wrp").Elem().FieldByName("Memory").Elem().FieldByName("Buf").Bytes()
	if len(buf) == 0 || cap(buf)%syscall.Getpagesize() != 0 {
		return errors.New("sqlbox: the memory of SQLite is not as expected")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mem = buf[:cap(buf)]
	blocks.Add(1)
	return nil
}

func (b *block) seeded() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seed = true
}

// watch cuts SQLite off when ctx has ended for longer than grace. The function it gives ends the watch, and says
// whether SQLite was cut off.
func (b *block) watch(ctx context.Context) (end func() bool) {
	b.mu.Lock()
	b.watched = true
	b.mu.Unlock()
	over, late := make(chan struct{}), grace
	stop := context.AfterFunc(ctx, func() {
		wait := time.NewTimer(late)
		defer wait.Stop()
		select {
		case <-over:
		case <-wait.C:
			b.take()
		}
	})
	return func() bool {
		stop()
		close(over)
		b.mu.Lock()
		defer b.mu.Unlock()
		b.watched = false
		return b.cut
	}
}

// take takes the right to the block away. Under the lock: never after the watch has ended, when the block can be
// somebody else's.
func (b *block) take() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.watched && b.seed && b.mem != nil && !b.cut {
		b.cut = syscall.Mprotect(b.mem, syscall.PROT_NONE) == nil
	}
}

// free gives the block back to the system, whatever state SQLite is in. All that SQLite had open is in it.
func (b *block) free() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.mem == nil {
		return nil
	}
	mem := b.mem
	b.mem = nil
	blocks.Add(-1)
	return unix.Munmap(mem)
}
