//go:build integration

package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/rqstore"
	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/httpx"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/once"
	"github.com/iRavenIO/odin/pkg/rq"
)

// The key of a request and what it made, in one transaction of the real rqlite.
func TestRequestKeys_Statements(t *testing.T) {
	s := prepare(t)
	s.migrate(t)
	ctx := t.Context()
	tenant := ids.New("tnt")
	store := rqstore.New(s.db, tenant)
	keys, err := store.Keys(clock.System{})
	require.NoError(t, err)
	user, member := ids.New("usr"), ids.New("usr")
	key := func() httpx.RequestKey {
		return httpx.RequestKey{Place: ids.New("plc"), User: httpx.UserHash(member), Request: "r"}
	}
	take := func(k httpx.RequestKey) (httpx.Claim, *httpx.Answer) {
		t.Helper()
		c, a, err := keys.Take(ctx, k, time.Minute, time.Hour)
		require.NoError(t, err)
		return c, a
	}
	found := func(c httpx.Claim) string { id, _ := once.Found(c.Context(ctx)); return id }
	again := func(k httpx.RequestKey, c httpx.Claim) httpx.Claim {
		t.Helper()
		require.NoError(t, c.Free(ctx))
		next, _ := take(k)
		require.NotNil(t, next)
		return next
	}
	t.Cleanup(func() { require.NoError(t, store.Forget(context.Background(), member)) })

	now := time.Now().UTC().Truncate(time.Millisecond)
	ask := func(c httpx.Claim) domain.AccessRequest {
		t.Helper()
		got, err := store.Ask(c.Context(ctx), domain.AccessRequest{ID: ids.New(domain.GrantPrefix), User: user, Member: member, Reason: "why", AskedAt: now})
		require.NoError(t, err)
		return got
	}
	k1, k2 := key(), key()
	c1, _ := take(k1)
	asked := ask(c1)
	c2, _ := take(k2)
	require.Equal(t, asked.ID, ask(c2).ID)
	require.Equal(t, asked.ID, found(again(k1, c1)))
	c2 = again(k2, c2)
	require.Equal(t, asked.ID, found(c2), "the key names the open one")
	held, err := c2.Keep(ctx, httpx.Answer{Status: 201, Body: []byte("why")}, time.Hour)
	require.NoError(t, err)
	require.True(t, held)
	_, kept := take(k2)
	require.Equal(t, "why", string(kept.Body))

	// A shared space, whose answer goes with it.
	k3 := key()
	c3, _ := take(k3)
	at := time.Now()
	space := func() domain.SharedRow {
		return domain.SharedRow{SharedSpace: domain.SharedSpace{ID: ids.New(domain.SpacePrefix), Name: ids.New("nam"), Version: 1}, CreatedAt: at, UpdatedAt: at}
	}
	row := space()
	require.NoError(t, store.SharedSpaces().Insert(c3.Context(ctx), row))
	_, err = c3.Keep(ctx, httpx.Answer{Status: 201}, time.Hour)
	require.NoError(t, err)
	// Another request takes it over; a third comes too late and has made nothing.
	k5, k6 := key(), key()
	c5, _ := take(k5)
	c6, _ := take(k6)
	next := row
	next.Version, next.UpdatedAt = 2, at.Add(time.Second)
	took, err := store.SharedSpaces().Update(c5.Context(ctx), next, 1)
	require.NoError(t, err)
	require.True(t, took)
	late := next
	late.UpdatedAt = at.Add(2 * time.Second)
	took, err = store.SharedSpaces().Update(c6.Context(ctx), late, 1)
	require.NoError(t, err)
	require.False(t, took)
	require.Empty(t, found(again(k6, c6)))
	c5 = again(k5, c5)
	require.Contains(t, found(c5), row.ID+"/")
	_, err = c5.Keep(ctx, httpx.Answer{Status: 201}, time.Hour)
	require.NoError(t, err)
	done, err := store.SharedSpaces().Remove(ctx, row.ID, at)
	require.NoError(t, err)
	require.True(t, done)
	c4, kept := take(k3)
	require.Nil(t, kept)
	require.Equal(t, row.ID, found(c4), "it is not made again")
	_, kept = take(k5)
	require.Nil(t, kept)

	// A run that lost its key writes nothing.
	lost := space()
	require.ErrorContains(t, store.SharedSpaces().Insert(c3.Context(ctx), lost), "idempotency_conflict")
	_, there, err := store.SharedSpaces().Row(ctx, lost.ID)
	require.NoError(t, err)
	require.False(t, there)

	other := ids.New("usr") // with nothing open, so that only the lost key stops it
	_, err = store.Ask(c3.Context(ctx), domain.AccessRequest{ID: ids.New(domain.GrantPrefix), User: other, Member: member, Reason: "why", AskedAt: now})
	require.ErrorContains(t, err, "idempotency_conflict")
	list, err := store.List(ctx, other, 10)
	require.NoError(t, err)
	require.Empty(t, list)

	require.NoError(t, store.Forget(ctx, member))
	rows, err := s.db.Query(ctx, rq.Strong, rq.Stmt{SQL: "SELECT 1 FROM muninn_request_key WHERE user = ?", Args: []any{httpx.UserHash(member)}})
	require.NoError(t, err)
	require.False(t, rows.Next())
}
