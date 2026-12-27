package vec

import (
	"context"

	"github.com/iRavenIO/muninn/internal/sqlbox"
)

// Live gives every item that is there, segment by segment. The set is loaded.
func (s *Set) Live(ctx context.Context, f func(Item) error) error {
	v := s.view()
	for _, i := range s.alive(v) {
		var failed error
		if err := s.segment(ctx, s.Folder.Segments[i], func(d *sqlbox.DB) error {
			return d.Each(ctx, sqlbox.Stmt{SQL: "SELECT rowid, id, vector, text, tags FROM item ORDER BY rowid"}, func(r sqlbox.Row) bool {
				if !v.has(i, r.Int(0)) {
					return true
				}
				it := Item{ID: string(r.Bytes(1)), Vector: append([]byte(nil), r.Bytes(2)...), Tags: string(r.Bytes(4))}
				if !r.Null(3) {
					text := string(r.Bytes(3))
					it.Text = &text
				}
				failed = f(it)
				return failed == nil
			})
		}); err != nil {
			return err
		}
		if failed != nil {
			return failed
		}
	}
	return nil
}

// Rows gives every row that the i-th segment holds, in its order, whatever later segments say of it: the items, and
// the marks with gone set.
func (s *Set) Rows(ctx context.Context, i int, f func(it Item, gone bool)) error {
	return s.segment(ctx, s.Folder.Segments[i], func(d *sqlbox.DB) error {
		return d.Each(ctx, sqlbox.Stmt{SQL: "SELECT id, vector, text, tags, gone FROM item ORDER BY rowid"}, func(r sqlbox.Row) bool {
			it := Item{ID: string(r.Bytes(0)), Vector: append([]byte(nil), r.Bytes(1)...), Tags: string(r.Bytes(3))}
			if !r.Null(2) {
				text := string(r.Bytes(2))
				it.Text = &text
			}
			f(it, r.Int(4) != 0)
			return true
		})
	})
}
