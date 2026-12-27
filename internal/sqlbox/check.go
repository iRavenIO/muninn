package sqlbox

import (
	"context"
	"errors"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

// object is a table or a view.
type object struct {
	name, kind string
	columns    []string
}

// Check says whether what a file runs later may run at all: what stands in a view, a trigger or a default is looked at
// by SQLite only when a statement comes to it, and that would be in the space of somebody who did not write it. Every
// table and view is prepared for reading, for a new row, a change and a removal. Nothing is run. It is the last thing
// that is asked of a connection.
func (d *DB) Check(ctx context.Context) error {
	return d.careful(ctx, func() error {
		all, err := d.objects()
		if err != nil {
			return err
		}
		if err := d.prepareAll(all); err != nil {
			return err
		}
		// The authorizer has said what it is asked about. The rest shows when the functions are not there.
		if err := forget(d.conn, d.guard.making); err != nil {
			return faulty{"setup"}
		}
		if err := d.prepareAll(all); errors.Is(err, sqlite3.ERROR) {
			return refused(NotAllowed)
		} else if err != nil {
			return err
		}
		return nil
	})
}

func (d *DB) objects() ([]object, error) {
	var all []object
	// SQLite keeps the parts of a search itself, and no trigger can stand on one.
	if err := d.each(Stmt{SQL: `SELECT name, type FROM pragma_table_list WHERE schema = 'main'
		AND type IN ('table', 'view') AND substr(name, 1, 7) <> 'sqlite_'`}, func(q *sqlite3.Stmt) (bool, error) {
		all = append(all, object{name: q.ColumnText(0), kind: q.ColumnText(1)})
		return true, nil
	}); err != nil {
		return nil, err
	}
	for i := range all {
		o := &all[i]
		// Generated columns are left out here, and nobody may set them.
		if err := d.each(Stmt{`SELECT name FROM pragma_table_info(?)`, []any{o.name}}, func(q *sqlite3.Stmt) (bool, error) {
			o.columns = append(o.columns, q.ColumnText(0))
			return true, nil
		}); err != nil {
			return nil, err
		}
	}
	return all, nil
}

func (d *DB) prepareAll(all []object) error {
	for _, o := range all {
		name := quoted(o.name)
		sets := make([]string, len(o.columns))
		for i, c := range o.columns {
			sets[i] = quoted(c) + " = " + quoted(c)
		}
		if err := d.look("SELECT * FROM " + name); err != nil {
			return err
		}
		for _, sql := range []string{"INSERT INTO " + name + " DEFAULT VALUES",
			"UPDATE " + name + " SET " + strings.Join(sets, ", "), "DELETE FROM " + name} {
			// A view without a trigger for it cannot be written to, and that is no fault.
			if err := d.look(sql); err != nil && (o.kind == "table" || !strings.Contains(err.Error(), "because it is a view")) {
				return err
			}
		}
	}
	return nil
}

// look prepares a statement and leaves it at that.
func (d *DB) look(sql string) error {
	q, err := d.prepare(Stmt{SQL: sql})
	if err != nil {
		return err
	}
	return q.Close()
}
