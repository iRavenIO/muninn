package rqstore

import (
	"context"

	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/rq"
)

// Keys is the table of the Idempotency-Keys.
func (s *Store) Keys(c clock.Clock) (*once.Keeper, error) { return once.Open(s.db, "muninn_", c) }

// make runs the statements that make a thing, and ties the Idempotency-Key of the request to its name in the same
// transaction. A name is used once. really is a query that gives a row if this request made the thing: the statements
// may have found no place for it, and then the key says that nothing was made.
func (s *Store) make(ctx context.Context, name string, really rq.Stmt, list ...rq.Stmt) ([]rq.Result, error) {
	if made := once.Made(ctx, name); len(made) > 0 {
		list = append(append(list, made...), rq.Stmt{SQL: `UPDATE muninn_request_key SET made = ''
			WHERE made = ? AND made <> '' AND NOT EXISTS (` + really.SQL + `)`, Args: append([]any{name}, really.Args...)})
	}
	got, err := s.db.Exec(ctx, list...)
	if once.TakenOver(err) {
		return nil, httpx.InProgress()
	}
	return got, err
}

// blank takes the kept answers that tell of things. The keys stay until their end, so that a repeat makes nothing
// again, and a run that is still at work can keep no answer any more. things is a query for the names.
func blank(things rq.Stmt) rq.Stmt {
	return rq.Stmt{SQL: `UPDATE muninn_request_key SET answer = NULL, claimed_until = 0, run = ''
		WHERE made <> '' AND made IN (` + things.SQL + `)`, Args: things.Args}
}
