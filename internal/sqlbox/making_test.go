package sqlbox

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// asMade runs the statements as for a template and gives the reason of the refusal, by them or by the check.
func asMade(t *testing.T, list ...string) string {
	t.Helper()
	f := New()
	defer f.Close()
	ctx, stop := Within(context.Background(), time.Minute)
	defer stop()
	d, err := OpenMaking(ctx, f, 4*megabyte)
	require.NoError(t, err)
	defer d.Close()
	in := make([]Stmt, len(list))
	for i, s := range list {
		in[i] = Stmt{SQL: s}
	}
	if _, err = d.Exec(ctx, in); err == nil {
		err = d.Check(ctx)
	}
	if err != nil {
		return reason(err)
	}
	return ""
}

// What a file is made of for many has to come out the same each time. A user's own statements may use the clock and
// chance.
func TestOpenMaking_NothingThatChanges(t *testing.T) {
	for _, call := range []string{"CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "date('now')", "time('now')", "datetime('now')",
		"julianday('now')", "strftime('%s', 'now')", "unixepoch()", "timediff('now', '2026-01-01')", "random()", "randomblob(4)",
		"changes()", "total_changes()", "last_insert_rowid()"} {
		for _, list := range [][]string{
			{`CREATE TABLE t (a)`, `INSERT INTO t VALUES (` + call + `)`},
			{`CREATE TABLE t (a DEFAULT (` + call + `))`},
			{`CREATE TABLE t (a)`, `CREATE VIEW v AS SELECT ` + call + ` AS a FROM t`},
		} {
			require.Equal(t, NotAllowed, asMade(t, list...), list)
		}
		// Some of these SQLite refuses by itself, as a mistake.
		require.Contains(t, []string{NotAllowed, "wrong"}, asMade(t, `CREATE TABLE t (a)`, `ALTER TABLE t ADD COLUMN b AS (a || `+call+`)`), call)
		_, why := checked(t, `CREATE TABLE t (a DEFAULT (`+call+`))`, `INSERT INTO t DEFAULT VALUES`)
		require.Empty(t, why, "in a space: "+call)
	}
}

// Behind the highest rowid SQLite takes the next one by chance.
func TestOpenMaking_TheHighestRowid(t *testing.T) {
	for _, list := range [][]string{
		{`CREATE TABLE t (a)`, `INSERT INTO t (rowid, a) VALUES (9223372036854775807, 1)`},
		{`CREATE TABLE t (a INTEGER PRIMARY KEY)`, `INSERT INTO t VALUES (5)`, `UPDATE t SET a = 9223372036854775807`},
	} {
		require.Equal(t, NotAllowed, asMade(t, list...), list)
		_, why := checked(t, list...)
		require.Empty(t, why, list)
	}
	require.Empty(t, asMade(t, `CREATE TABLE t (a)`, `INSERT INTO t (rowid, a) VALUES (9223372036854775806, 1)`, `INSERT INTO t (rowid, a) VALUES (3, 2)`))
	require.Equal(t, NotAllowed, asMade(t, `CREATE TABLE t (a)`, `INSERT INTO t (rowid, a) VALUES (9223372036854775806, 1)`,
		`INSERT INTO t VALUES (2)`), "this one gets the highest")
}
