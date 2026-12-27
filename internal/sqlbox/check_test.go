package sqlbox

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// checked runs the statements on an empty file and gives the reason of the refusal, by them or by the check.
func checked(t *testing.T, list ...string) (ran bool, why string) {
	t.Helper()
	f := New()
	defer f.Close()
	ctx, stop := Within(context.Background(), time.Minute)
	defer stop()
	d, err := OpenWrite(ctx, f, 4*megabyte)
	require.NoError(t, err)
	defer d.Close()
	in := make([]Stmt, len(list))
	for i, s := range list {
		in[i] = Stmt{SQL: s}
	}
	if _, err := d.Exec(ctx, in); err != nil {
		return false, reason(err)
	}
	if err := d.Check(ctx); err != nil {
		return true, reason(err)
	}
	return true, ""
}

// What nobody could use later, or what calls a function that is not allowed, is refused while its writer looks on.
func TestCheck_WhatIsRunLater(t *testing.T) {
	const table = `CREATE TABLE t (a, b)`
	for name, c := range map[string]struct {
		want string
		list []string
	}{
		"plain": {"", []string{table, `CREATE INDEX i ON t (lower(a))`, `CREATE VIEW v AS SELECT upper(a) FROM t`,
			`CREATE TRIGGER g AFTER INSERT ON t BEGIN UPDATE t SET b = lower(new.a) WHERE rowid = new.rowid; END`}},
		"names that need care": {"", []string{`CREATE TABLE "a "" ; b" ("x ""y" DEFAULT 1, "select")`}},
		"generated":            {"", []string{`CREATE TABLE t (a, b AS (a + 1), c AS (a) STORED)`}},
		"search": {"", []string{`CREATE VIRTUAL TABLE s USING fts5(x)`, table,
			`CREATE TRIGGER g AFTER INSERT ON t BEGIN INSERT INTO s (x) VALUES (new.a); END`}},
		"no key of its own":             {"", []string{`CREATE TABLE t (a PRIMARY KEY, b) WITHOUT ROWID`}},
		"a view that is written to":     {"", []string{table, `CREATE VIEW v AS SELECT a FROM t`, `CREATE TRIGGER g INSTEAD OF INSERT ON v BEGIN INSERT INTO t (a) VALUES (new.a); END`}},
		"a function in a view":          {NotAllowed, []string{table, `CREATE VIEW v AS SELECT sqlite_version() FROM t`}},
		"in a view of a view":           {NotAllowed, []string{table, `CREATE VIEW w AS SELECT sqlite_version() AS a`, `CREATE VIEW v AS SELECT a FROM w`}},
		"in a trigger of an insert":     {NotAllowed, []string{table, `CREATE TRIGGER g AFTER INSERT ON t BEGIN SELECT sqlite_version(); END`}},
		"in a trigger of an update":     {NotAllowed, []string{table, `CREATE TRIGGER g AFTER UPDATE OF b ON t BEGIN SELECT sqlite_version(); END`}},
		"in a trigger of a delete":      {NotAllowed, []string{table, `CREATE TRIGGER g BEFORE DELETE ON t BEGIN SELECT sqlite_version(); END`}},
		"a function that is not there":  {NotAllowed, []string{table, `CREATE TRIGGER g BEFORE DELETE ON t BEGIN SELECT load_extension(old.a); END`}},
		"in the condition of a trigger": {NotAllowed, []string{table, `CREATE TRIGGER g AFTER DELETE ON t WHEN sqlite_version() > 1 BEGIN SELECT 1; END`}},
		"in a trigger on a view": {NotAllowed, []string{table, `CREATE VIEW v AS SELECT a FROM t`,
			`CREATE TRIGGER g INSTEAD OF UPDATE ON v BEGIN SELECT sqlite_version(); END`}},
		"one that is not there, on a view": {NotAllowed, []string{table, `CREATE VIEW v AS SELECT a FROM t`,
			`CREATE TRIGGER g INSTEAD OF DELETE ON v BEGIN SELECT load_extension(old.a); END`}},
		"a module in a view":   {NotAllowed, []string{`CREATE VIEW v AS SELECT * FROM pragma_function_list`}},
		"a table that is away": {Wrong, []string{`CREATE VIEW v AS SELECT * FROM gone`}},
		"a trigger that fails": {Wrong, []string{table, `CREATE TRIGGER g AFTER INSERT ON t BEGIN INSERT INTO gone VALUES (1); END`}},
	} {
		t.Run(name, func(t *testing.T) {
			ran, why := checked(t, c.list...)
			require.True(t, ran, why)
			require.Equal(t, c.want, why)
		})
	}
}

// These never come as far as the check, or do not pass it.
func TestCheck_WhatATemplateMayNotHold(t *testing.T) {
	for _, list := range [][]string{
		{`CREATE VIRTUAL TABLE v USING rtree(a, b, c)`}, {`CREATE VIRTUAL TABLE v USING generate_series`},
		{`ATTACH 'x' AS y`}, {`PRAGMA writable_schema = 1`}, {`VACUUM INTO 'x'`},
		{`CREATE TABLE t (a DEFAULT (sqlite_version()))`}, {`CREATE TABLE t (a CHECK (sqlite_version() > a))`},
		{`CREATE TABLE t (a, b AS (sqlite_compileoption_used(a)))`},
		{`CREATE TABLE t (a)`, `CREATE INDEX i ON t (sqlite_compileoption_used(a))`},
	} {
		_, why := checked(t, list...)
		require.NotEmpty(t, why, list)
	}
}

func TestCheck_RunsNothing(t *testing.T) {
	f := made(t, `CREATE TABLE t (a DEFAULT 1)`, `INSERT INTO t VALUES (7)`)
	ctx, stop := Within(context.Background(), time.Minute)
	defer stop()
	d, err := OpenWrite(ctx, f, 4*megabyte)
	require.NoError(t, err)
	defer d.Close()
	require.NoError(t, d.Check(ctx))
	rows(t, f, `[[7]]`, `SELECT a FROM t`)
}

func TestCheck_ManyParts(t *testing.T) {
	var list []string
	for i := range MaxStatements {
		list = append(list, fmt.Sprintf(`CREATE TABLE t%d (a UNIQUE, b UNIQUE, c UNIQUE)`, i))
	}
	ran, why := checked(t, list...)
	require.True(t, ran, why)
	require.Empty(t, why)
	// Each part takes a page of the file, so the size of the file bounds how many there are.
	for i := range list {
		list[i] = fmt.Sprintf(`CREATE TABLE t%d (a UNIQUE, b UNIQUE, c UNIQUE, d UNIQUE, e UNIQUE, f UNIQUE, g UNIQUE, h UNIQUE, i UNIQUE, j UNIQUE, k UNIQUE)`, i)
	}
	ran, why = checked(t, list...)
	require.False(t, ran)
	require.Equal(t, "file_too_large", why)
}
