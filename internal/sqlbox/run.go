package sqlbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"math"
	"strconv"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/iRavenIO/odin/pkg/errs"
)

// The bounds of one request.
const (
	MaxRows       = 10_000
	MaxBytes      = 8 << 20 // of the rows as JSON
	MaxStatements = 100
)

// Stmt is one statement and the values for its places: nil, int64, float64, string or []byte.
type Stmt struct {
	SQL    string
	Params []any
}

// Answer is what a query gave. Rows is the JSON of a list of rows, each a list of values. It lies in pieces, like a
// file, and Close gives them back.
type Answer struct {
	Columns   []string
	Rows      *File
	Truncated bool
}

// written appends to an answer.
type written struct {
	*File
	quoted []byte // is used again for each text
}

// add appends b if the answer stays within its bound, with room for what ends it.
func (w *written) add(b ...byte) bool {
	if w.size+int64(len(b)) > MaxBytes-2 {
		return false
	}
	_, err := w.WriteAt(b, w.size)
	return err == nil
}

// prepare makes the one statement that s.SQL has to be.
func (d *DB) prepare(s Stmt) (*sqlite3.Stmt, error) {
	if len(s.SQL) > maxStatement {
		return nil, refused(TooLong)
	}
	// SQLite reads up to a zero byte: what stands behind it would be run by nobody and seen by nobody.
	if strings.ContainsRune(s.SQL, 0) {
		return nil, refused(Wrong)
	}
	d.guard.altering = false
	q, rest, err := d.conn.Prepare(s.SQL)
	if err != nil {
		return nil, err
	}
	if q == nil {
		return nil, refused(Several)
	}
	if err := d.bind(q, s.Params); err != nil {
		_ = q.Close()
		return nil, err
	}
	// White space and comments may follow, and nothing else.
	for rest != "" {
		more, next, err := d.conn.Prepare(rest)
		if more != nil || err != nil || len(next) >= len(rest) {
			_ = more.Close()
			_ = q.Close()
			d.guard.refused = false
			return nil, refused(Several)
		}
		rest = next
	}
	return q, nil
}

func (d *DB) bind(q *sqlite3.Stmt, params []any) error {
	if len(params) != q.BindCount() {
		return refused(Params)
	}
	for i, p := range params {
		var err error
		switch v := p.(type) {
		case nil:
			err = q.BindNull(i + 1)
		case int64:
			err = q.BindInt64(i+1, v)
		case float64:
			err = q.BindFloat(i+1, v)
		case string:
			err = q.BindText(i+1, v)
		case []byte:
			err = q.BindBlob(i+1, v)
		default:
			err = refused(Params)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// each runs a statement and gives every row to f, until f says that it is enough. A statement is closed only when
// nothing panicked: after a panic nothing more is asked of SQLite.
func (d *DB) each(s Stmt, f func(q *sqlite3.Stmt) (more bool, err error)) error {
	q, err := d.prepare(s)
	if err != nil {
		return err
	}
	return d.steps(q, f)
}

func (d *DB) steps(q *sqlite3.Stmt, f func(q *sqlite3.Stmt) (more bool, err error)) error {
	for q.Step() {
		if more, err := f(q); err != nil || !more {
			_ = q.Close()
			return err
		}
	}
	// What a statement failed with is told here, and by its end too.
	err := q.Err()
	if end := q.Close(); err == nil {
		err = end
	}
	return err
}

// Query runs one statement that reads. The answer ends before the row that would pass a bound.
func (d *DB) Query(ctx context.Context, s Stmt) (Answer, error) {
	out := Answer{Columns: []string{}, Rows: New()}
	out.Rows.room.most = MaxBytes + pieceSize
	w := &written{File: out.Rows}
	w.add('[')
	err := d.careful(ctx, func() error {
		q, err := d.prepare(s)
		if err != nil {
			return err
		}
		no := ""
		switch {
		case !q.ReadOnly():
			no = NotAllowed
		case q.ColumnCount() > maxColumns:
			no = Columns
		}
		if no != "" {
			_ = q.Close()
			return refused(no)
		}
		for i := range q.ColumnCount() {
			out.Columns = append(out.Columns, q.ColumnName(i))
		}
		rows := 0
		return d.steps(q, func(q *sqlite3.Stmt) (bool, error) {
			before := w.size
			if rows == MaxRows || rows > 0 && !w.add(',') || !w.row(q) {
				out.Truncated = true
				return false, w.Truncate(before)
			}
			rows++
			return true, nil
		})
	})
	if err != nil {
		out.Rows.Close()
		return Answer{}, err
	}
	_, err = w.WriteAt([]byte("]"), w.size)
	return out, err
}

// row writes one row, or says that it does not fit.
func (w *written) row(q *sqlite3.Stmt) bool {
	if !w.add('[') {
		return false
	}
	for i := range q.ColumnCount() {
		if i > 0 && !w.add(',') || !w.value(q, i) {
			return false
		}
	}
	return w.add(']')
}

func (w *written) value(q *sqlite3.Stmt, i int) bool {
	b := w.quoted[:0]
	switch q.ColumnType(i) {
	case sqlite3.INTEGER:
		b = whole(b, q.ColumnInt64(i))
	case sqlite3.FLOAT:
		b = fraction(b, q.ColumnFloat(i))
	case sqlite3.TEXT:
		// What is no UTF-8 in it becomes the character that says so; the error tells no more than that.
		b, _ = jsontext.AppendQuote(b, q.ColumnRawText(i))
	case sqlite3.BLOB:
		raw := q.ColumnRawBlob(i)
		b = append(b, `{"$blob":"`...)
		b = append(base64.StdEncoding.AppendEncode(b, raw), `"}`...)
	default:
		b = append(b, "null"...)
	}
	w.quoted = b
	return w.add(b...)
}

// whole writes an integer, as text where a reader of JSON would round it.
func whole(b []byte, n int64) []byte {
	if n > 1<<53 || n < -(1<<53) {
		return append(strconv.AppendInt(append(b, '"'), n, 10), '"')
	}
	return strconv.AppendInt(b, n, 10)
}

// fraction writes a number with a fraction. JSON has none that is endless.
func fraction(b []byte, f float64) []byte {
	switch {
	case math.IsInf(f, 1):
		return append(b, `"Infinity"`...)
	case math.IsInf(f, -1):
		return append(b, `"-Infinity"`...)
	}
	j, _ := json.Marshal(f) // fails only for what SQLite never gives: what is no number is NULL there
	return append(b, j...)
}

// Exec runs the statements in one transaction and gives the number of rows they changed themselves. After an error
// the file holds a part of the change: it is thrown away.
func (d *DB) Exec(ctx context.Context, list []Stmt) (int64, error) {
	var changed int64
	err := d.careful(ctx, func() error {
		if err := d.mine("BEGIN IMMEDIATE"); err != nil {
			return err
		}
		for i, s := range list {
			before := d.conn.TotalChanges()
			if err := d.each(s, func(*sqlite3.Stmt) (bool, error) { return true, nil }); err != nil {
				return numbered(d.told(ctx, err), i)
			}
			if d.guard.last {
				return numbered(refused(NotAllowed), i)
			}
			if d.conn.TotalChanges() != before {
				changed += d.conn.Changes()
			}
		}
		return d.mine("COMMIT")
	})
	if err != nil {
		return 0, err
	}
	return changed, nil
}

// numbered says which statement was refused, by its place in the list.
func numbered(err error, i int) error {
	if e, ok := err.(*errs.Error); ok && e.Code == "sql_refused" {
		return errs.New(e.Code, map[string]any{"reason": e.Details["reason"], "statement": i})
	}
	return err
}

// mine runs a statement that begins or ends the transaction, which no caller may.
func (d *DB) mine(sql string) error {
	d.guard.own = true
	defer func() { d.guard.own = false }()
	return d.each(Stmt{SQL: sql}, func(*sqlite3.Stmt) (bool, error) { return true, nil })
}
