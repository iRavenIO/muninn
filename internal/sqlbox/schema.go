package sqlbox

import (
	"context"
	"errors"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

// Schema is what a table file holds.
type Schema struct {
	Tables      []Table `json:"tables"`
	UserVersion int64   `json:"user_version"`
}

// Table is one table, a full-text one among them. Views, and the tables that SQLite keeps for itself, are left out.
type Table struct {
	Name    string   `json:"name"`
	Columns []Column `json:"columns"`
	Indexes []Index  `json:"indexes"`
	// WithoutRowid is that a row has no rowid: only its primary key names it.
	WithoutRowid bool `json:"-"`
}

// Column is one column. PK is its place in the primary key, from 1, or 0.
type Column struct {
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	NotNull bool    `json:"notnull"`
	PK      int64   `json:"pk"`
	Default *string `json:"default"`
}

// Index is one index. A column of it is null where it is an expression.
type Index struct {
	Name    string    `json:"name"`
	Unique  bool      `json:"unique"`
	Columns []*string `json:"columns"`
}

// maxParts is how many tables, columns and indexes a schema may tell of.
const maxParts = 10_000

// Schema reads the tables, their columns and their indexes.
func (d *DB) Schema(ctx context.Context) (Schema, error) {
	out := Schema{Tables: []Table{}}
	parts := 0
	// Every statement here is fixed; a name of the file goes in as a value.
	bytes := 0
	text := func(q *sqlite3.Stmt, i int) string {
		s := q.ColumnText(i)
		bytes += len(s)
		return s
	}
	textOrNil := func(q *sqlite3.Stmt, i int) *string {
		if q.ColumnType(i) == sqlite3.NULL {
			return nil
		}
		s := text(q, i)
		return &s
	}
	each := func(sql string, params []any, f func(q *sqlite3.Stmt) error) error {
		return d.each(Stmt{sql, params}, func(q *sqlite3.Stmt) (bool, error) {
			if parts++; parts > maxParts || bytes > MaxBytes {
				return false, refused(Stopped)
			}
			return true, f(q)
		})
	}
	err := d.careful(ctx, func() error {
		if err := each("PRAGMA user_version", nil, func(q *sqlite3.Stmt) error {
			out.UserVersion = q.ColumnInt64(0)
			return nil
		}); err != nil {
			return err
		}
		virtual := map[int]bool{}
		if err := each(`SELECT name, type, wr FROM pragma_table_list WHERE schema = 'main' AND type IN ('table', 'virtual')
			AND substr(name, 1, 7) <> 'sqlite_' ORDER BY name`, nil, func(q *sqlite3.Stmt) error {
			virtual[len(out.Tables)] = q.ColumnText(1) == "virtual"
			out.Tables = append(out.Tables, Table{Name: text(q, 0), Columns: []Column{}, Indexes: []Index{},
				WithoutRowid: q.ColumnBool(2)})
			return nil
		}); err != nil {
			return err
		}
		for i := range out.Tables {
			t := &out.Tables[i]
			if err := each(`SELECT name, type, "notnull", pk, dflt_value FROM pragma_table_info(?)`, []any{t.Name}, func(q *sqlite3.Stmt) error {
				t.Columns = append(t.Columns, Column{text(q, 0), text(q, 1), q.ColumnBool(2), q.ColumnInt64(3), textOrNil(q, 4)})
				return nil
			}); err != nil {
				// A virtual table of a kind that we do not have: it is there, and nothing can be told of it.
				if virtual[i] && errors.Is(err, sqlite3.ERROR) {
					t.Columns = []Column{}
					continue
				}
				return err
			}
			if err := each(`SELECT name, "unique" FROM pragma_index_list(?) ORDER BY name`, []any{t.Name}, func(q *sqlite3.Stmt) error {
				t.Indexes = append(t.Indexes, Index{text(q, 0), q.ColumnBool(1), []*string{}})
				return nil
			}); err != nil {
				return err
			}
			for j := range t.Indexes {
				x := &t.Indexes[j]
				if err := each(`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, []any{x.Name}, func(q *sqlite3.Stmt) error {
					x.Columns = append(x.Columns, textOrNil(q, 0))
					return nil
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return Schema{}, err
	}
	return out, nil
}

// refEnd ends the name of a column whose values are read as references.
const refEnd = "_ref"

// Refs gives the values of every column whose name ends in _ref, each once: those that keep says yes to, at most
// most of them, by table, column and value.
func (d *DB) Refs(ctx context.Context, most int, keep func(string) bool) ([]string, error) {
	var out []string
	err := d.careful(ctx, func() error {
		var from [][2]string
		if err := d.each(Stmt{SQL: `SELECT t.name, c.name FROM pragma_table_list AS t, pragma_table_info(t.name) AS c
			WHERE t.schema = 'main' AND t.type = 'table' AND lower(substr(c.name, -4)) = '` + refEnd + `'
			AND octet_length(c.name) <= 1000 AND octet_length(t.name) <= 1000 ORDER BY 1, 2`},
			func(q *sqlite3.Stmt) (bool, error) {
				from = append(from, [2]string{q.ColumnText(0), q.ColumnText(1)})
				return len(from) < maxParts, nil
			}); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, f := range from {
			// A name cannot be a value here. In quotes, with its own quotes doubled, it can be nothing else.
			column, table := quoted(f[1]), quoted(f[0])
			// Its kind and its length are asked for in the two ways that do not read it: one can be too long to read.
			err := d.each(Stmt{SQL: "SELECT DISTINCT " + column + " FROM " + table + " WHERE typeof(" + column +
				") = 'text' AND octet_length(" + column + ") <= 200 ORDER BY 1"}, func(q *sqlite3.Stmt) (bool, error) {
				if v := q.ColumnText(0); !seen[v] && keep(v) {
					seen[v] = true
					out = append(out, v)
				}
				return len(out) < most, nil
			})
			if err != nil || len(out) >= most {
				return err
			}
		}
		return nil
	})
	return out, err
}

func quoted(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
