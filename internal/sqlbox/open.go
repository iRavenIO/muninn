// Package sqlbox runs SQL that a stranger wrote on one table file, and lets it reach nothing else. It is the only package that imports the SQLite binding.
package sqlbox

import (
	"context"
	"errors"
	"math"
	"runtime/debug"
	"strings"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	"github.com/ncruces/go-sqlite3/vfs"

	"github.com/iRavenIO/odin/pkg/logx"
)

// The bounds of one connection.
const (
	heap      = 16 << 20 // all that SQLite itself holds; it also bounds how many words a search can have
	readSpare = 32 << 20 // beside the file: what a sort and a big query put aside
	saveSpare = 64 << 20 // the same for a write, with what the file grows by
	answers   = 16 << 20 // an answer, and the longest value of it while it is written

	maxValue     = 1 << 20   // the bytes of one value, and of one row of a table
	maxStatement = 100 << 10 // the bytes of one statement
	maxColumns   = 100       // the columns of an answer
	MaxParams    = 1000
	maxArgs      = 64 // of one function
)

// ReadNeed is the most memory that a read of a file of size bytes takes, the file included.
func ReadNeed(size int64) int64 { return size + readSpare + heap + answers }

// WriteNeed is the most memory that a write to a file of size bytes takes: the file and its journal, which can hold
// all of it again.
func WriteNeed(size int64) int64 { return 2*size + saveSpare + heap + answers }

// bounds are those of one connection. A test may set them higher, to give a function more than a statement can. room is
// for the file and what is put aside; 0 is what the statements of a stranger get.
type bounds struct {
	heap  int64
	value int
	room  int64
}

var usual = bounds{heap: heap, value: maxValue}

// DB is a connection to one table file. It is used by one goroutine and works once: after an error nothing more is
// asked of it.
type DB struct {
	conn  *sqlite3.Conn
	name  string // of its layer
	layer *layer
	guard guard
	block block
	// broken is that SQLite failed inside. What it holds is not looked at again.
	broken bool
}

// Within gives a statement its time.
func Within(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, d, errTime)
}

// OpenRead opens a file that no statement can change.
func OpenRead(ctx context.Context, f *File) (*DB, error) { return open(ctx, f, false, usual) }

// OpenWrite opens a file for changes; it may grow to most bytes. After an error the file is of no use.
func OpenWrite(ctx context.Context, f *File, most int64) (*DB, error) {
	f.most, f.full = most, false
	return open(ctx, f, true, usual)
}

// OpenMaking is OpenWrite for statements that are run again on other files and have to do the same there each time: what
// can answer something else a second time is refused.
func OpenMaking(ctx context.Context, f *File, most int64) (*DB, error) {
	d, err := OpenWrite(ctx, f, most)
	if err != nil {
		return nil, err
	}
	d.guard.making = true
	d.conn.UpdateHook(func(op sqlite3.AuthorizerActionCode, _, _ string, row int64) {
		d.guard.last = d.guard.last || row == math.MaxInt64 && op != sqlite3.AUTH_DELETE
	})
	return d, nil
}

// OpenAdding is OpenWrite for statements that only add: the file is somebody's, and nothing of it is taken away.
func OpenAdding(ctx context.Context, f *File, most int64) (*DB, error) {
	d, err := OpenWrite(ctx, f, most)
	if err != nil {
		return nil, err
	}
	if err := d.askShadows(ctx); err != nil {
		d.Close()
		return nil, err
	}
	d.guard.adding = true
	return d, nil
}

// askShadows asks the schema of the file which tables a full text index keeps for itself: in those alone rows are
// deleted while nothing else may be.
func (d *DB) askShadows(ctx context.Context) error {
	d.guard.shadows = map[string]bool{}
	return d.careful(ctx, func() error {
		q, _, err := d.conn.Prepare("SELECT name FROM pragma_table_list WHERE type = 'shadow'")
		if err != nil {
			return err
		}
		for q.Step() {
			d.guard.shadows[strings.ToLower(q.ColumnText(0))] = true
		}
		return errors.Join(q.Err(), q.Close())
	})
}

func open(ctx context.Context, f *File, write bool, b bounds) (_ *DB, err error) {
	// A connection keeps to its own room, whatever its neighbours do.
	switch f.room.most = f.size + readSpare; {
	case b.room > 0:
		f.room.most = b.room
	case write:
		f.room.most = 2*f.size + saveSpare
	}
	d := &DB{layer: &layer{room: f.room, table: &f.file}, guard: guard{write: write}}
	d.name = d.layer.register()
	defer func() {
		if err != nil {
			d.Close()
		}
	}()
	err = d.careful(ctx, func() error { return fault(d.connect(ctx, b)) })
	return d, err
}

// connect opens the connection, bounds it and sets what a statement may name.
func (d *DB) connect(ctx context.Context, b bounds) (err error) {
	uri := "file:" + mainName + "?vfs=" + d.name
	if !d.guard.write {
		uri += "&mode=ro&immutable=1"
	}
	if d.conn, err = sqlite3.OpenContext(sqlite3.WithMaxMemory(ctx, b.heap), uri); err != nil {
		return err
	}
	if err := d.block.hold(d.conn); err != nil {
		return err
	}
	c := d.conn
	c.SetInterrupt(ctx)
	for _, l := range []struct {
		what sqlite3.LimitCategory
		most int
	}{
		{sqlite3.LIMIT_LENGTH, b.value}, {sqlite3.LIMIT_SQL_LENGTH, maxStatement}, {sqlite3.LIMIT_ATTACHED, 0},
		{sqlite3.LIMIT_EXPR_DEPTH, 200}, {sqlite3.LIMIT_FUNCTION_ARG, maxArgs}, {sqlite3.LIMIT_COMPOUND_SELECT, 100},
		{sqlite3.LIMIT_VARIABLE_NUMBER, MaxParams}, {sqlite3.LIMIT_TRIGGER_DEPTH, 32}, {sqlite3.LIMIT_WORKER_THREADS, 0},
	} {
		c.Limit(l.what, l.most)
		if now := c.Limit(l.what, -1); now > l.most {
			return errors.New("sqlbox: a limit was not taken")
		}
	}
	for _, s := range []struct {
		what sqlite3.DBConfig
		on   bool
	}{
		{sqlite3.DBCONFIG_DEFENSIVE, true}, {sqlite3.DBCONFIG_TRUSTED_SCHEMA, false}, {sqlite3.DBCONFIG_WRITABLE_SCHEMA, false},
		{sqlite3.DBCONFIG_ENABLE_ATTACH_CREATE, false}, {sqlite3.DBCONFIG_ENABLE_ATTACH_WRITE, false},
	} {
		if is, err := c.Config(s.what, s.on); err != nil || is != s.on {
			return errors.Join(err, errors.New("sqlbox: a setting was not taken"))
		}
	}
	// SQLite asks the system for random bytes once, straight into its memory, and the system would end the process if
	// that memory were taken away in this moment. The first who wants them is the search, when it starts; at the end
	// of its start it has the schema of the file read, which can take time. So from the first look at the file on, and
	// not before, SQLite may be cut off.
	d.layer.read = func() {
		d.block.seeded()
		d.layer.read = nil
	}
	if err := fts5.RegisterCustom(c, func(a *fts5.API) error {
		d.block.seeded()
		// Their time grows with the square of the hits. The authorizer refuses them by name, but FTS5 also calls what
		// a file or a search names as its rank, and asks nobody: so they are put out of the way here.
		no := func(_ fts5.Context, ctx sqlite3.Context, _ ...sqlite3.Value) { ctx.ResultError(sqlite3.AUTH) }
		return errors.Join(a.CreateFunction("highlight", no), a.CreateFunction("snippet", no))
	}); err != nil {
		return err
	}
	if err := replaceFunctions(c, b.value); err != nil {
		return err
	}
	if err := removeUnnamed(c); err != nil {
		return err
	}
	// Last: from here on nothing runs that it does not allow. Without it there is no connection.
	return c.SetAuthorizer(d.guard.decide)
}

// careful runs f, and turns what goes wrong in it into the error the caller gets. SQLite says that it is out of
// memory by a panic, and a fault in it is one too: the connection is then thrown away. What the panic says is not
// told or logged, since it can quote a statement.
func (d *DB) careful(ctx context.Context, f func() error) (err error) {
	if d.broken {
		return refused(Stopped)
	}
	d.guard.refused, d.guard.deleting = false, false
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	end := d.block.watch(ctx)
	defer func() {
		v, cut := recover(), end()
		switch {
		case cut:
			// Also when f had just ended: nothing more can be asked of the connection.
			d.broken = true
			logx.Event(ctx, "muninn.sql.stopped", logx.ErrorKind("time"))
			err = d.told(ctx, ctx.Err())
		case v != nil:
			d.broken = true
			logx.Event(ctx, "muninn.sql.stopped", logx.ErrorKind("panic"))
			err = refused(Stopped)
			if ctx.Err() != nil {
				err = d.told(ctx, ctx.Err())
			}
		}
	}()
	return d.told(ctx, f())
}

// Close ends the connection. The file stays with who opened it. SQLite is not asked: a change was committed or its
// file is thrown away, and all else of it lies in the block.
func (d *DB) Close() {
	if d.conn == nil {
		return
	}
	d.conn, d.broken = nil, true
	vfs.Unregister(d.name)
	d.layer.end()
	if err := d.block.free(); err != nil {
		logx.Event(context.Background(), "muninn.sql.fault", logx.ErrorKind("memory"))
	}
}
