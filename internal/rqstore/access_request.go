// Package rqstore holds every SQL statement of Muninn, one file per table.
package rqstore

import (
	"context"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/rq"
)

// Store is the tables of one installation.
type Store struct {
	db     *rq.DB
	tenant string
}

// New works on the tables of the tenant.
func New(db *rq.DB, tenant string) *Store { return &Store{db, tenant} }

const requestColumns = `id, user, member, reason, state, asked_at, until`

type row interface{ Scan(dest ...any) error }

func scanRequest(from row) (domain.AccessRequest, error) {
	var r domain.AccessRequest
	var asked int64
	var until *int64
	if err := from.Scan(&r.ID, &r.User, &r.Member, &r.Reason, &r.State, &asked, &until); err != nil {
		return domain.AccessRequest{}, err
	}
	r.AskedAt = time.UnixMilli(asked).UTC()
	if until != nil {
		r.Until = time.UnixMilli(*until).UTC()
	}
	return r, nil
}

func (s *Store) requests(ctx context.Context, level rq.Level, sql string, args ...any) ([]domain.AccessRequest, error) {
	rows, err := s.db.Query(ctx, level, rq.Stmt{SQL: "SELECT " + requestColumns + " FROM muninn_access_request " + sql,
		Args: args})
	if err != nil {
		return nil, err
	}
	var out []domain.AccessRequest
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Ask keeps r unless the member already has a request open with the user, and gives the open one; a no that is less
// than a day old refuses it. One statement decides, so two that ask at once neither make two nor pass the day.
func (s *Store) Ask(ctx context.Context, r domain.AccessRequest) (domain.AccessRequest, error) {
	at := r.AskedAt.UnixMilli()
	since := r.AskedAt.Add(-domain.AskAgainAfter).UnixMilli()
	insert := rq.Stmt{SQL: `INSERT INTO muninn_access_request
		(id, user, member, reason, state, asked_at, tenant_id, created_at, updated_at)
		SELECT ?, ?, ?, ?, 'asked', ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM muninn_access_request
			WHERE tenant_id = ? AND (id = ? OR user = ? AND member = ?
				AND (state = 'asked' OR state = 'refused' AND answered_at > ?)))`,
		Args: []any{r.ID, r.User, r.Member, r.Reason, at, s.tenant, at, at, s.tenant, r.ID, r.User, r.Member, since}}
	list := []rq.Stmt{insert}
	if made := once.Made(ctx, r.ID); len(made) > 0 {
		// The key names the request that the answer tells of: the open one, when this one was not needed.
		list = append(append(list, made...), rq.Stmt{SQL: `UPDATE muninn_request_key SET made = COALESCE((SELECT id FROM
				muninn_access_request WHERE tenant_id = ? AND user = ? AND member = ? AND state = 'asked' LIMIT 1), '')
			WHERE made = ? AND NOT EXISTS (SELECT 1 FROM muninn_access_request WHERE id = ?)`,
			Args: []any{s.tenant, r.User, r.Member, r.ID, r.ID}})
	}
	if _, err := s.db.Exec(ctx, list...); once.TakenOver(err) {
		return domain.AccessRequest{}, httpx.InProgress()
	} else if err != nil {
		return domain.AccessRequest{}, err
	}
	// The one just made, even if it was answered in between, or else the open one.
	got, err := s.requests(ctx, rq.Weak,
		`WHERE tenant_id = ? AND user = ? AND member = ? AND (state = 'asked' OR id = ?) ORDER BY id = ? DESC LIMIT 1`,
		s.tenant, r.User, r.Member, r.ID, r.ID)
	if err != nil {
		return domain.AccessRequest{}, err
	}
	if len(got) > 0 {
		return got[0], nil
	}
	var refused int64
	err = s.db.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: `SELECT answered_at FROM muninn_access_request
		WHERE tenant_id = ? AND user = ? AND member = ? AND state = 'refused' AND answered_at > ?
		ORDER BY answered_at DESC LIMIT 1`, Args: []any{s.tenant, r.User, r.Member, since}}, &refused)
	switch {
	case errs.Is(err, "not_found"):
		// The open one was answered yes between the two statements. A repeat may do it, so this is no answer to keep.
		return domain.AccessRequest{}, errs.New("store_unavailable", map[string]any{"reason": "busy"})
	case err != nil:
		return domain.AccessRequest{}, err
	}
	return domain.AccessRequest{}, domain.TooSoon(time.UnixMilli(refused).Sub(r.AskedAt) + domain.AskAgainAfter)
}

// Get reads one request of a user.
func (s *Store) Get(ctx context.Context, user, id string) (domain.AccessRequest, bool, error) {
	got, err := s.requests(ctx, rq.Weak, `WHERE tenant_id = ? AND user = ? AND id = ?`, s.tenant, user, id)
	if err != nil || len(got) == 0 {
		return domain.AccessRequest{}, false, err
	}
	return got[0], true, nil
}

// List gives the user's requests, newest first.
func (s *Store) List(ctx context.Context, user string, limit int) ([]domain.AccessRequest, error) {
	return s.requests(ctx, rq.Weak, `WHERE tenant_id = ? AND user = ? ORDER BY asked_at DESC, rowid DESC LIMIT ?`,
		s.tenant, user, limit)
}

// Answer sets the state of a request that is still asked.
func (s *Store) Answer(ctx context.Context, user, id, state string, at, until time.Time) error {
	var end any
	if !until.IsZero() {
		end = until.UnixMilli()
	}
	_, err := s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_access_request SET state = ?, answered_at = ?, until = ?,
		updated_at = ? WHERE tenant_id = ? AND user = ? AND id = ? AND state = 'asked'`,
		Args: []any{state, at.UnixMilli(), end, at.UnixMilli(), s.tenant, user, id}})
	return err
}

// End ends every consent the user gave the member.
func (s *Store) End(ctx context.Context, user, member string, at time.Time) error {
	_, err := s.db.Exec(ctx, rq.Stmt{SQL: `UPDATE muninn_access_request SET state = 'ended', updated_at = ?
		WHERE tenant_id = ? AND user = ? AND member = ? AND state = 'granted'`,
		Args: []any{at.UnixMilli(), s.tenant, user, member}})
	return err
}

// Forget removes every request that was made to the user, with the user's answers, and every one that the user made as a
// member, with the reason that was given. The answers kept for a repeat go too: those that tell of these requests, and
// all that the user got.
func (s *Store) Forget(ctx context.Context, user string) error {
	// Proof: the caller (who.Gate.forgetUser) comes here only after the header went, which needs the user's row.
	const theirs = `muninn_access_request WHERE tenant_id = ? AND (user = ? OR member = ?)`
	args := []any{s.tenant, user, user}
	if _, err := s.db.Exec(ctx, blank(rq.Stmt{SQL: `SELECT id FROM ` + theirs, Args: args}),
		rq.Stmt{SQL: `DELETE FROM ` + theirs, Args: args}); err != nil {
		return err
	}
	keys, err := s.Keys(clock.System{}) // Forget asks no clock
	if err != nil {
		return err
	}
	return keys.Forget(ctx, user)
}

// Newest gives the last request of the member to the user, and when it was answered.
func (s *Store) Newest(ctx context.Context, user, member string) (domain.AccessRequest, time.Time, bool, error) {
	got, err := s.requests(ctx, rq.Weak, `WHERE tenant_id = ? AND user = ? AND member = ? ORDER BY asked_at DESC, rowid DESC LIMIT 1`,
		s.tenant, user, member)
	if err != nil || len(got) == 0 {
		return domain.AccessRequest{}, time.Time{}, false, err
	}
	var answered int64
	err = s.db.QueryOne(ctx, rq.Weak, rq.Stmt{SQL: `SELECT COALESCE(answered_at, 0) FROM muninn_access_request
		WHERE tenant_id = ? AND id = ?`, Args: []any{s.tenant, got[0].ID}}, &answered)
	if err != nil {
		return domain.AccessRequest{}, time.Time{}, false, err
	}
	return got[0], time.UnixMilli(answered).UTC(), true, nil
}

// Live gives the id of a consent that holds at now. The read is as fresh as a write needs.
func (s *Store) Live(ctx context.Context, user, member string, now time.Time) (string, bool, error) {
	got, err := s.requests(ctx, rq.Weak,
		`WHERE tenant_id = ? AND user = ? AND member = ? AND state = 'granted' AND until > ? ORDER BY until DESC LIMIT 1`,
		s.tenant, user, member, now.UnixMilli())
	if err != nil || len(got) == 0 {
		return "", false, err
	}
	return got[0].ID, true, nil
}
