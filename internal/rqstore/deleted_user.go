package rqstore

import (
	"context"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/rq"
)

// DeletedUsers is the table of the users who were deleted.
type DeletedUsers struct{ s *Store }

// DeletedUsers works on the table of deleted users.
func (s *Store) DeletedUsers() DeletedUsers { return DeletedUsers{s} }

// Add notes that a user was deleted. A row that still waits stays as it is; one that is done waits again.
func (t DeletedUsers) Add(ctx context.Context, user string, at time.Time) error {
	ms := at.UnixMilli()
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `INSERT INTO muninn_deleted_user (id, since, next_at, tenant_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO UPDATE SET state = 'waiting', tries = 0, since = excluded.since,
			next_at = excluded.next_at, updated_at = excluded.updated_at
		WHERE muninn_deleted_user.state = 'done' AND muninn_deleted_user.tenant_id = excluded.tenant_id`,
		Args: []any{user, ms, ms, t.s.tenant, ms, ms}})
	return err
}

// Due gives those whose next try has come, the longest waiting first.
func (t DeletedUsers) Due(ctx context.Context, now time.Time, limit int) ([]domain.DeletedUser, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT id, tries, since FROM muninn_deleted_user
		WHERE tenant_id = ? AND state = 'waiting' AND next_at <= ? ORDER BY next_at, id LIMIT ?`,
		Args: []any{t.s.tenant, now.UnixMilli(), limit}})
	if err != nil {
		return nil, err
	}
	var out []domain.DeletedUser
	for got.Next() {
		var u domain.DeletedUser
		var since int64
		if err := got.Scan(&u.ID, &u.Tries, &since); err != nil {
			return nil, err
		}
		u.Since = time.UnixMilli(since).UTC()
		out = append(out, u)
	}
	return out, nil
}

// Later notes that the try after tries others failed, and when the next is.
func (t DeletedUsers) Later(ctx context.Context, user string, tries int, at, next time.Time) error {
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_deleted_user SET tries = ?, next_at = ?, updated_at = ?
		WHERE tenant_id = ? AND id = ? AND state = 'waiting' AND tries = ?`,
		Args: []any{tries + 1, next.UnixMilli(), at.UnixMilli(), t.s.tenant, user, tries}})
	return err
}

// Done notes that all of the user's is gone or on its way.
func (t DeletedUsers) Done(ctx context.Context, user string, at time.Time) error {
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_deleted_user SET state = 'done', updated_at = ?
		WHERE tenant_id = ? AND id = ? AND state = 'waiting'`, Args: []any{at.UnixMilli(), t.s.tenant, user}})
	return err
}

// Waiting is how many are not done, and since when the oldest of them waits.
func (t DeletedUsers) Waiting(ctx context.Context) (n int, since time.Time, err error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT count(*), coalesce(min(since), 0) FROM muninn_deleted_user
		WHERE tenant_id = ? AND state = 'waiting'`, Args: []any{t.s.tenant}})
	if err != nil {
		return 0, time.Time{}, err
	}
	var ms int64
	if got.Next() {
		err = got.Scan(&n, &ms)
	}
	return n, time.UnixMilli(ms).UTC(), err
}

// Again lets one who was done wait again. It never makes a row: only Heimdall's message does.
func (t DeletedUsers) Again(ctx context.Context, user string, at time.Time) error {
	ms := at.UnixMilli()
	_, err := t.s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_deleted_user SET state = 'waiting', tries = 0, since = ?, next_at = ?,
		updated_at = ? WHERE tenant_id = ? AND id = ? AND state = 'done'`, Args: []any{ms, ms, ms, t.s.tenant, user}})
	return err
}

// Known says that the user has a row, waiting or done: the proof that the user was deleted.
func (t DeletedUsers) Known(ctx context.Context, user string) (bool, error) {
	got, err := t.s.db.Query(ctx, rq.Weak, rq.Stmt{SQL: `SELECT 1 FROM muninn_deleted_user WHERE tenant_id = ? AND id = ?`,
		Args: []any{t.s.tenant, user}})
	return err == nil && got.Next(), err
}

// Deleted says that it is known that the owner of a space is no more: the user was deleted, or the shared space was
// removed. What no row says is not known.
func (s *Store) Deleted(ctx context.Context, owner string) (bool, error) {
	if ids.Prefix(owner) == domain.SpacePrefix {
		row, found, err := s.SharedSpaces().Row(ctx, owner)
		return found && row.Deleted, err
	}
	return s.DeletedUsers().Known(ctx, owner)
}

// RemoveAgain lets the sweeps of the service `store` remove the space of such an owner once more. It changes nothing
// of an owner who is not known to be deleted.
func (s *Store) RemoveAgain(ctx context.Context, owner string, at time.Time) error {
	if ids.Prefix(owner) != domain.SpacePrefix {
		return s.DeletedUsers().Again(ctx, owner, at)
	}
	_, err := s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_shared_space SET state = 'ready'
		WHERE tenant_id = ? AND id = ? AND deleted_at IS NOT NULL AND state = 'removed'`, Args: []any{s.tenant, owner}})
	return err
}
