package sqlbox

import (
	"context"
	"errors"
	"strings"
)

// Counts gives the number of rows of each table of the file, those that full text tables keep for themselves aside.
func (d *DB) Counts(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{}
	err := d.careful(ctx, func() error {
		var names []string
		q, _, err := d.conn.Prepare("SELECT name FROM pragma_table_list WHERE schema = 'main' AND type IN ('table', 'virtual') AND substr(name, 1, 7) <> 'sqlite_'")
		if err != nil {
			return err
		}
		for q.Step() {
			names = append(names, q.ColumnText(0))
		}
		if err := errors.Join(q.Err(), q.Close()); err != nil {
			return err
		}
		for _, name := range names {
			q, _, err := d.conn.Prepare(`SELECT count(*) FROM main."` + strings.ReplaceAll(name, `"`, `""`) + `"`)
			if err != nil {
				return err
			}
			if q.Step() {
				out[name] = q.ColumnInt64(0)
			}
			if err := errors.Join(q.Err(), q.Close()); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// FullText says whether the table of that name is a virtual one: the only kind made here is a full text table.
func (d *DB) FullText(ctx context.Context, table string) (found bool, _ error) {
	err := d.careful(ctx, func() error {
		q, _, err := d.conn.Prepare("SELECT name FROM pragma_table_list WHERE type = 'virtual'")
		if err != nil {
			return err
		}
		for q.Step() {
			found = found || strings.EqualFold(q.ColumnText(0), table)
		}
		return errors.Join(q.Err(), q.Close())
	})
	return found, err
}
