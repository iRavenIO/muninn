package rqstore

import (
	"context"
	"slices"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/rq"
)

// Reindex is the table of the orders to build anew, and of what has followed them.
type Reindex struct{ s *Store }

// Reindex works on the tables of the orders.
func (s *Store) Reindex() Reindex { return Reindex{s} }

// Start writes the order, unless one of its kind is running. Then it gives that one and false.
func (t Reindex) Start(ctx context.Context, o domain.Order) (domain.Order, bool, error) {
	ms := o.At.UnixMilli()
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `INSERT INTO muninn_reindex (tenant_id, kind, number, name, ordered_by, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'running', ?, ?) ON CONFLICT (tenant_id, kind) DO UPDATE SET number = excluded.number, name = excluded.name,
			ordered_by = excluded.ordered_by, state = 'running', dimension = 0, counted = 0, items = 0, characters = 0, held = '',
			created_at = excluded.created_at, updated_at = excluded.updated_at
		WHERE muninn_reindex.state = 'done'`,
		Args: []any{t.s.tenant, o.Kind, o.Number, o.Name, o.By, ms, ms}})
	if err != nil || got[0].RowsAffected == 1 {
		return o, err == nil, err
	}
	all, err := t.Orders(ctx)
	if err != nil {
		return o, false, err
	}
	for _, was := range all {
		if was.Kind == o.Kind {
			// A statement that was sent twice finds its own work.
			return was, was.Number == o.Number && was.By == o.By, nil
		}
	}
	return o, false, nil
}

// Orders gives the newest order of each kind, running or done.
func (t Reindex) Orders(ctx context.Context) ([]domain.Order, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT o.kind, o.number, o.name, o.dimension, o.ordered_by, o.state,
		o.counted, o.items, o.characters, o.held, o.created_at,
		(SELECT count(*) FROM muninn_reindex_space AS s WHERE s.tenant_id = o.tenant_id AND s.kind = o.kind AND s.number = o.number),
		(SELECT count(*) FROM muninn_reindex_space AS s WHERE s.tenant_id = o.tenant_id AND s.kind = o.kind AND s.number = o.number AND s.reason <> '')
		FROM muninn_reindex AS o WHERE o.tenant_id = ? ORDER BY o.kind`, Args: []any{t.s.tenant}})
	if err != nil {
		return nil, err
	}
	var out []domain.Order
	for got.Next() {
		var o domain.Order
		var state string
		var at, counted int64
		if err := got.Scan(&o.Kind, &o.Number, &o.Name, &o.Dimension, &o.By, &state, &counted, &o.Items, &o.Characters, &o.Held, &at,
			&o.Followed, &o.FailedSpaces); err != nil {
			return nil, err
		}
		o.Done, o.Counted, o.At = state == "done", counted == 1, time.UnixMilli(at).UTC()
		out = append(out, o)
	}
	return out, nil
}

// Change writes what a running order of this kind and number is now: its number, name, length, totals and hold.
func (t Reindex) Change(ctx context.Context, number int64, o domain.Order, at time.Time) (bool, error) {
	counted := 0
	if o.Counted {
		counted = 1
	}
	got, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_reindex SET number = ?, name = ?, dimension = ?, counted = ?, items = ?,
		characters = ?, held = ?, updated_at = ? WHERE tenant_id = ? AND kind = ? AND number = ? AND state = 'running'`,
		Args: []any{o.Number, o.Name, o.Dimension, counted, o.Items, o.Characters, o.Held, at.UnixMilli(), t.s.tenant, o.Kind, number}})
	return err == nil && got[0].RowsAffected == 1, err
}

// Followed gives the spaces that have followed the order of this kind and number.
func (t Reindex) Followed(ctx context.Context, kind string, number int64) (map[string]bool, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT owner FROM muninn_reindex_space
		WHERE tenant_id = ? AND kind = ? AND number = ?`, Args: []any{t.s.tenant, kind, number}})
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for got.Next() {
		var owner string
		if err := got.Scan(&owner); err != nil {
			return nil, err
		}
		out[owner] = true
	}
	return out, nil
}

// Follow notes that the space has followed, how many of its collections failed, and why it failed as a whole.
func (t Reindex) Follow(ctx context.Context, kind string, number int64, owner string, failed int, reason string, at time.Time) error {
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `INSERT INTO muninn_reindex_space (tenant_id, kind, owner, number, failed, reason, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (tenant_id, kind, owner) DO UPDATE SET number = excluded.number,
			failed = excluded.failed, reason = excluded.reason, updated_at = excluded.updated_at`,
		Args: []any{t.s.tenant, kind, owner, number, failed, reason, at.UnixMilli()}})
	return err
}

// Collections gives what is noted under the order for the collections of a space, by the id of their description.
func (t Reindex) Collections(ctx context.Context, number int64, owner string) (map[string]domain.Rebuilt, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT file_id, state, reason, base, first, missing FROM muninn_reindex_collection
		WHERE tenant_id = ? AND owner = ? AND number = ?`, Args: []any{t.s.tenant, owner, number}})
	if err != nil {
		return nil, err
	}
	out := map[string]domain.Rebuilt{}
	for got.Next() {
		r := domain.Rebuilt{Owner: owner}
		var first int64 // the database has no other whole numbers
		if err := got.Scan(&r.File, &r.State, &r.Reason, &r.Base, &first, &r.Missing); err != nil {
			return nil, err
		}
		r.First = uint64(first)
		out[r.File] = r
	}
	return out, nil
}

// Note writes how far a collection is.
func (t Reindex) Note(ctx context.Context, number int64, r domain.Rebuilt, at time.Time) error {
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `INSERT INTO muninn_reindex_collection (tenant_id, owner, file_id, number, state, reason, base,
		first, missing, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (tenant_id, owner, file_id) DO UPDATE SET number = excluded.number,
			state = excluded.state, reason = excluded.reason, base = excluded.base, first = excluded.first, missing = excluded.missing, updated_at = excluded.updated_at`,
		Args: []any{t.s.tenant, r.Owner, r.File, number, r.State, r.Reason, r.Base, int64(r.First), r.Missing, at.UnixMilli()}})
	return err
}

// Refuse names an item whose text was not taken for good.
func (t Reindex) Refuse(ctx context.Context, number int64, r domain.Rebuilt, at time.Time) error {
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `INSERT INTO muninn_reindex_item (tenant_id, owner, file_id, item, number, reason, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (tenant_id, owner, file_id, item) DO UPDATE SET number = excluded.number,
			reason = excluded.reason, updated_at = excluded.updated_at`,
		Args: []any{t.s.tenant, r.Owner, r.File, r.Item, number, r.Reason, at.UnixMilli()}})
	return err
}

// Failed gives at most 100 of the spaces and collections that failed under the order. A space that failed as a whole
// has no File.
func (t Reindex) Failed(ctx context.Context, kind string, number int64) ([]domain.Rebuilt, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT owner, '', '', reason, 0 FROM muninn_reindex_space
		WHERE tenant_id = ? AND kind = ? AND number = ? AND reason <> ''
		UNION ALL SELECT owner, file_id, '', reason, missing FROM muninn_reindex_collection WHERE tenant_id = ? AND number = ? AND state IN ('failed', 'waiting')
		UNION ALL SELECT owner, file_id, item, reason, 0 FROM muninn_reindex_item WHERE tenant_id = ? AND number = ?
		ORDER BY 1, 2, 3 LIMIT 100`, Args: []any{t.s.tenant, kind, number, t.s.tenant, number, t.s.tenant, number}})
	if err != nil {
		return nil, err
	}
	var out []domain.Rebuilt
	for got.Next() {
		r := domain.Rebuilt{State: domain.RebuildFailed}
		if err := got.Scan(&r.Owner, &r.File, &r.Item, &r.Reason, &r.Missing); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Finish notes that every space has followed.
func (t Reindex) Finish(ctx context.Context, kind string, number int64, at time.Time) error {
	list := []rq.Stmt{{SQL: `UPDATE muninn_reindex SET state = 'done', held = '', updated_at = ?
		WHERE tenant_id = ? AND kind = ? AND number = ?`, Args: []any{at.UnixMilli(), t.s.tenant, kind, number}}}
	// What was noted under older numbers that no running order has any more goes. The newest stays: it is what the
	// administrator reads.
	for _, table := range perSpace {
		list = append(list, rq.Stmt{SQL: `DELETE FROM ` + table + ` WHERE tenant_id = ? AND number < ?
			AND number NOT IN (SELECT number FROM muninn_reindex WHERE tenant_id = ?)`, Args: []any{t.s.tenant, number, t.s.tenant}})
	}
	_, err := t.s.db.Exec(ctx, list...)
	return err
}

// perSpace are the tables that hold rows of a space.
var perSpace = []string{"muninn_reindex_space", "muninn_reindex_collection", "muninn_reindex_item"}

// Forget removes what is noted of a space that is gone.
func (t Reindex) Forget(ctx context.Context, owner string) error {
	var list []rq.Stmt
	for _, table := range perSpace {
		list = append(list, rq.Stmt{SQL: `DELETE FROM ` + table + ` WHERE tenant_id = ? AND owner = ?`, Args: []any{t.s.tenant, owner}})
	}
	_, err := t.s.db.Exec(ctx, list...)
	return err
}

// Renew writes the embedding name and the length of its vectors into every collection step of every version of every
// template: a space that is behind runs the older ones. It gives the ids of the templates that are to be tried again,
// and of those whose steps cannot be read.
func (t Templates) Renew(ctx context.Context, name string, dimension int, at time.Time) (again, broken []string, err error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT template_id, version, steps FROM muninn_template_version
		WHERE tenant_id = ? ORDER BY template_id, version`, Args: []any{t.s.tenant}})
	if err != nil {
		return nil, nil, err
	}
	for got.Next() {
		var id, was string
		var version int
		if err := got.Scan(&id, &version, &was); err != nil {
			return nil, nil, err
		}
		steps, err := domain.DecodeSteps(was)
		if err != nil {
			broken = append(broken, id)
			continue
		}
		stale := false
		for i := range steps {
			if steps[i].Embed && (steps[i].EmbedName != name || steps[i].Dimension != dimension) {
				stale = true
				steps[i].EmbedName, steps[i].Dimension = name, dimension
			}
		}
		if !stale {
			continue
		}
		text, err := domain.EncodeSteps(steps)
		if err != nil {
			broken = append(broken, id)
			continue
		}
		done, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_template_version SET steps = ?, updated_at = ?
			WHERE tenant_id = ? AND template_id = ? AND version = ? AND steps = ?`,
			Args: []any{text, at.UnixMilli(), t.s.tenant, id, version, was}})
		if err != nil || done[0].RowsAffected != 1 {
			again = append(again, id) // it was changed meanwhile, or could not be written
		}
	}
	return slices.Compact(again), slices.Compact(broken), nil
}
