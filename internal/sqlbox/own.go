package sqlbox

import (
	"context"
	"errors"
	"iter"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

// Files that Muninn writes for itself, such as the segments of a collection, are read and written by statements that
// Muninn wrote. The rules of a connection hold for these too. They sort nothing and answer row by row, so they need
// little memory beside the file, and many can be open at once.
const (
	ownHeap  = 8 << 20
	ownSpare = 1 << 20
)

// ScanNeed is the most memory that a scan of a file of size bytes takes, the file included.
func ScanNeed(size int64) int64 { return size + pieceSize + ownSpare + ownHeap }

// FillNeed is the most memory that a new file takes that may grow to most bytes.
func FillNeed(most int64) int64 { return most + pieceSize + ownSpare + ownHeap }

// OpenScan opens a file to go over its rows with Each. The distances between vectors can be called.
func OpenScan(ctx context.Context, f *File) (*DB, error) {
	d, err := open(ctx, f, false, bounds{ownHeap, maxValue, f.size + pieceSize + ownSpare})
	if err != nil {
		return nil, err
	}
	if err := d.careful(ctx, func() error { return addDistances(d.conn) }); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// OpenFill opens a new file for Fill; it may grow to most bytes.
func OpenFill(ctx context.Context, f *File, most int64) (*DB, error) {
	f.most, f.full = most, false
	return open(ctx, f, true, bounds{ownHeap, maxValue, most + pieceSize + ownSpare})
}

// Erase has what is deleted from now on overwritten: else it stays readable in the free places of the file. FTS5 does the
// same for the words of its index only when a table asks for it itself.
func (d *DB) Erase(ctx context.Context) error {
	return d.careful(ctx, func() error { return d.mine("PRAGMA secure_delete = ON") })
}

// Row is one row of an answer. It is good until the function that got it returns.
type Row struct{ q *sqlite3.Stmt }

func (r Row) Null(i int) bool     { return r.q.ColumnType(i) == sqlite3.NULL }
func (r Row) Int(i int) int64     { return r.q.ColumnInt64(i) }
func (r Row) Float(i int) float64 { return r.q.ColumnFloat(i) }

// Bytes are those of a text or a blob, where SQLite holds them: who keeps them copies them.
func (r Row) Bytes(i int) []byte {
	switch r.q.ColumnType(i) {
	case sqlite3.TEXT:
		return r.q.ColumnRawText(i)
	case sqlite3.BLOB:
		return r.q.ColumnRawBlob(i)
	}
	return nil
}

// Each runs one statement that reads, and gives each row to f until f says that it has enough.
func (d *DB) Each(ctx context.Context, s Stmt, f func(Row) (more bool)) error {
	return d.careful(ctx, func() error {
		return d.each(s, func(q *sqlite3.Stmt) (bool, error) { return f(Row{q}), nil })
	})
}

// Fill makes a table and puts the rows into it, in one transaction: insert is one statement, run once for each row
// with its values. After an error the file is thrown away.
func (d *DB) Fill(ctx context.Context, create, insert string, rows iter.Seq[[]any]) error {
	return d.careful(ctx, func() error {
		if err := d.mine("BEGIN IMMEDIATE"); err != nil {
			return err
		}
		if err := d.each(Stmt{SQL: create}, func(*sqlite3.Stmt) (bool, error) { return true, nil }); err != nil {
			return err
		}
		q, _, err := d.conn.Prepare(insert)
		if err != nil {
			return err
		}
		for r := range rows {
			if err := d.bind(q, r); err != nil {
				return errors.Join(err, q.Close())
			}
			if err := q.Exec(); err != nil {
				_ = q.Close()
				return err
			}
		}
		if err := q.Close(); err != nil {
			return err
		}
		return d.mine("COMMIT")
	})
}
