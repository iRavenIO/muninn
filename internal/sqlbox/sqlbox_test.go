package sqlbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/iRavenIO/odin/pkg/errs"
)

const megabyte = 1 << 20

// made is a file with the statements run in it.
func made(t testing.TB, list ...string) *File {
	t.Helper()
	f := New()
	t.Cleanup(f.Close)
	if _, err := change(t, f, 64*megabyte, list...); err != nil {
		t.Fatalf("a file for the test: %v %v", err, reason(err))
	}
	return f
}

func change(t testing.TB, f *File, most int64, list ...string) (int64, error) {
	t.Helper()
	ctx, stop := Within(context.Background(), time.Minute)
	defer stop()
	d, err := OpenWrite(ctx, f, most)
	if err != nil {
		return 0, err
	}
	defer d.Close()
	in := make([]Stmt, len(list))
	for i, s := range list {
		in[i] = Stmt{SQL: s}
	}
	return d.Exec(ctx, in)
}

// told is an answer whose rows are read.
type told struct {
	Answer
	Rows string
}

func read(t testing.TB, a Answer, err error) (told, error) {
	t.Helper()
	if err != nil {
		return told{}, err
	}
	b, bad := io.ReadAll(a.Rows.Reader())
	if bad != nil || !json.Valid(b) {
		t.Fatalf("the rows are no JSON: %v", bad)
	}
	a.Rows.Close()
	return told{a, string(b)}, nil
}

func ask(t testing.TB, f *File, sql string, params ...any) (told, error) {
	t.Helper()
	return askIn(t, f, time.Minute, sql, params...)
}

func askIn(t testing.TB, f *File, d time.Duration, sql string, params ...any) (told, error) {
	t.Helper()
	ctx, stop := Within(context.Background(), d)
	defer stop()
	db, err := OpenRead(ctx, f)
	if err != nil {
		return told{}, err
	}
	defer db.Close()
	a, err := db.Query(ctx, Stmt{sql, params})
	return read(t, a, err)
}

func reason(err error) string {
	var e *errs.Error
	if !errors.As(err, &e) {
		return fmt.Sprintf("not one of ours: %v", err)
	}
	if e.Code != "sql_refused" {
		return e.Code
	}
	return fmt.Sprint(e.Details["reason"])
}

func rows(t testing.TB, f *File, want, sql string, params ...any) {
	t.Helper()
	a, err := ask(t, f, sql, params...)
	if err != nil {
		t.Errorf("%.200s: %s", sql, reason(err))
	} else if a.Rows != want {
		t.Errorf("%.200s: %.300s, want %.300s", sql, a.Rows, want)
	}
}

func TestAuthorizer(t *testing.T) {
	f := made(t, "CREATE TABLE t(a, b)", "INSERT INTO t VALUES (1, 'x')", "CREATE VIRTUAL TABLE n USING fts5(x)")
	for name, sql := range map[string]string{
		"attach": "ATTACH '/etc/passwd' AS x", "attach_memory": "ATTACH ':memory:' AS x", "detach": "DETACH main",
		"begin": "BEGIN", "commit": "COMMIT", "rollback": "ROLLBACK", "savepoint": "SAVEPOINT a", "release": "RELEASE a",
		"vacuum": "VACUUM", "vacuum_into": "VACUUM INTO '/tmp/x'",
		"load_extension": "SELECT load_extension('/tmp/x')", "readfile": "SELECT readfile('/etc/passwd')",
		"writefile": "SELECT writefile('/tmp/x', 'a')", "edit": "SELECT edit('a', 'b')",
		"fts3_tokenizer": "SELECT fts3_tokenizer('simple')", "sqlite_log": "SELECT sqlite_log(1, 'a')",
		"regexp": "SELECT regexp('a', 'a')", "json_patch": "SELECT json_patch('{}', '{}')",
		"jsonb_patch": "SELECT jsonb_patch('{}', '{}')", "decimal": "SELECT decimal('1')", "uuid": "SELECT uuid()", "unhex": "SELECT unhex('61', ' ')",
		"snippet":         "SELECT snippet(n, 0, 'a', 'b', 'c', 5) FROM n WHERE n MATCH 'x'",
		"highlight":       "SELECT highlight(n, 0, 'a', 'b') FROM n WHERE n MATCH 'x'",
		"rename_function": "SELECT sqlite_rename_quotefix('main', 'a')",
		"generate_series": "SELECT * FROM generate_series(1, 2)", "dbstat": "SELECT * FROM dbstat",
		"dbpage": "SELECT * FROM sqlite_dbpage", "sqlite_stmt": "SELECT * FROM sqlite_stmt",
		"pragma_table_function": "SELECT * FROM pragma_database_list", "pragma_functions": "SELECT * FROM pragma_function_list",
		"fts3": "CREATE VIRTUAL TABLE z USING fts3(a)", "rtree": "CREATE VIRTUAL TABLE z USING rtree(a, b, c)",
		"fts5vocab":  "CREATE VIRTUAL TABLE z USING fts5vocab(n, row)",
		"temp_table": "CREATE TEMP TABLE z(a)", "temp_view": "CREATE TEMP VIEW z AS SELECT 1",
		"temp_trigger": "CREATE TEMP TRIGGER z AFTER INSERT ON t BEGIN SELECT 1; END",
		"schema_table": "UPDATE sqlite_schema SET sql = 'x'", "schema_delete": "DELETE FROM sqlite_schema",
		"shadow_table":    "DELETE FROM n_data",
		"writable_schema": "PRAGMA writable_schema = 1", "temp_store_directory": "PRAGMA temp_store_directory = '/tmp'",
		"data_store_directory": "PRAGMA data_store_directory = '/tmp'", "journal_mode": "PRAGMA journal_mode = off",
		"cache_size": "PRAGMA cache_size = 100000000", "mmap_size": "PRAGMA mmap_size = 1000000",
		"trusted_schema": "PRAGMA trusted_schema = 1", "soft_heap_limit": "PRAGMA hard_heap_limit = 0",
		"foreign_keys": "PRAGMA foreign_keys = off", "database_list": "PRAGMA database_list",
		"page_size": "PRAGMA page_size = 512", "data_version": "PRAGMA data_version = 5",
		"integrity_check": "PRAGMA integrity_check", "application_id": "PRAGMA application_id = 7",
		"load_extension_entry": "SELECT Load_Extension('/tmp/x', 'main')", "fts4": "CREATE VIRTUAL TABLE z USING fts4(a)",
		"series_table": "CREATE VIRTUAL TABLE z USING generate_series", "fts5vocab_read": "SELECT * FROM fts5vocab",
		"temp_schema": "SELECT * FROM temp.sqlite_schema", "temp_in_temp": "CREATE TABLE temp.z(a)",
		"regexp_like": "SELECT regexp_like('a', 'a')", "ieee754": "SELECT ieee754(1.0)", "base64": "SELECT base64('a')",
		"uuid_str": "SELECT uuid_str('a')", "sqlite_version": "SELECT sqlite_version()", "sqlite_offset": "SELECT sqlite_offset(a) FROM t",
		"end": "END", "vacuum_main": "VACUUM main", "module_list": "SELECT * FROM pragma_module_list",
		"unknown_pragma": "PRAGMA no_such_pragma = 1", "explain_attach": "EXPLAIN ATTACH 'x' AS y",
	} {
		t.Run(name, func(t *testing.T) {
			// Also for what the build does not have at all: to the caller an unknown name of the list is a no like the others.
			if _, err := ask(t, f, sql); reason(err) != NotAllowed {
				t.Errorf("a query: %v", reason(err))
			}
			g := made(t, "CREATE TABLE t(a, b)", "CREATE VIRTUAL TABLE n USING fts5(x)")
			if _, err := change(t, g, 64*megabyte, sql); reason(err) != NotAllowed {
				t.Errorf("a change: %v", reason(err))
			}
			making := made(t, "CREATE TABLE t(a, b)", "CREATE VIRTUAL TABLE n USING fts5(x)")
			ctx, stop := Within(context.Background(), time.Minute)
			defer stop()
			d, err := OpenMaking(ctx, making, 64*megabyte)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if _, err := d.Exec(ctx, []Stmt{{SQL: sql}}); reason(err) != NotAllowed {
				t.Errorf("a template: %v", reason(err))
			}
		})
	}
	// What is merely not there, or misspelt, is wrong: nobody forbade it. So is a table that has such a name in its words.
	for _, sql := range []string{"SELECT no_such_function(1)", "SELECT * FROM no_such_table", "SELECT load_extension FROM t",
		"SELEC load_extension('x')", "SELECT no_such_function('no such function: load_extension')", "VACUUM ' INTO",
		"SELECT * FROM \"no such table: dbstat\""} {
		if _, err := ask(t, f, sql); reason(err) != Wrong {
			t.Errorf("%s: %v", sql, reason(err))
		}
		if _, err := change(t, made(t, "CREATE TABLE t(a, b)"), 64*megabyte, sql); reason(err) != Wrong {
			t.Errorf("%s as a change: %v", sql, reason(err))
		}
	}
	// What only a change may.
	for name, sql := range map[string]string{
		"insert": "INSERT INTO t VALUES (1, 2)", "update": "UPDATE t SET a = 1", "delete": "DELETE FROM t",
		"returning": "DELETE FROM t RETURNING a", "create_table": "CREATE TABLE z(a)", "create_index": "CREATE INDEX z ON t(a)",
		"create_view": "CREATE VIEW z AS SELECT 1", "create_trigger": "CREATE TRIGGER z AFTER INSERT ON t BEGIN SELECT 1; END",
		"drop_table": "DROP TABLE t", "alter": "ALTER TABLE t ADD COLUMN z", "reindex": "REINDEX", "analyze": "ANALYZE",
		"user_version": "PRAGMA user_version = 4", "fts5": "CREATE VIRTUAL TABLE z USING fts5(a)",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ask(t, f, sql); reason(err) != NotAllowed {
				t.Errorf("a query: %v", reason(err))
			}
			if _, err := change(t, made(t, "CREATE TABLE t(a, b)"), 64*megabyte, sql); err != nil {
				t.Errorf("a change: %v", reason(err))
			}
		})
	}
}

// FTS5 calls a function by a name that stands in the file, or in the text of a search, and no authorizer sees it.
func TestAuthorizer_FunctionsOfARank(t *testing.T) {
	for _, call := range []string{"snippet(0, 'a', 'b', 'c', 5)", "highlight(0, 'a', 'b')"} {
		arg := strings.ReplaceAll(call, "'", "''")
		list := []string{"CREATE VIRTUAL TABLE n USING fts5(x)", "INSERT INTO n VALUES ('the raven flies')"}
		f := made(t, append(list, "INSERT INTO n(n, rank) VALUES ('rank', '"+arg+"')")...)
		for _, sql := range []string{"SELECT rank FROM n WHERE n MATCH 'raven'", "SELECT x FROM n WHERE n MATCH 'raven' ORDER BY rank"} {
			if a, err := ask(t, f, sql); reason(err) != NotAllowed {
				t.Errorf("%s of the file: %v %v", call, a.Rows, reason(err))
			}
		}
		if a, err := ask(t, made(t, list...), "SELECT rank FROM n WHERE n MATCH 'raven' AND rank MATCH '"+arg+"'"); reason(err) != NotAllowed {
			t.Errorf("%s of the search: %v %v", call, a.Rows, reason(err))
		}
	}
}

// What a table of a file from outside calls (a generated column, a check, an index) was looked up when SQLite read the
// file, and is not asked about again. So what may not be called is not there at all.
func TestAuthorizer_FunctionsOfAFile(t *testing.T) {
	path := t.TempDir() + "/x.db"
	for _, call := range []string{"unhex(a, a)", "json_patch(a, a)", "jsonb_patch(a, a)", "decimal_mul(a, a)", "regexp(a, a)", "base64(a)", "snippet(a)"} {
		for name, table := range map[string]string{
			"column": "CREATE TABLE t(a, b AS (" + call + "))", "stored": "CREATE TABLE t(a, b AS (" + call + ") STORED)",
			"check": "CREATE TABLE t(a, b, CHECK (" + call + " IS NOT 5))", "index": "CREATE TABLE t(a, b); CREATE INDEX i ON t(" + call + ")",
			"default": "CREATE TABLE t(a, b DEFAULT (" + strings.ReplaceAll(call, "a", "'1'") + "))",
			"view":    "CREATE TABLE u(a); CREATE VIEW t AS SELECT a, " + call + " AS b FROM u; INSERT INTO u VALUES ('1')",
		} {
			_ = os.Remove(path)
			c, err := sqlite3.Open("file:" + path)
			if err != nil {
				t.Fatal(err)
			}
			err = c.Exec(table)
			if err == nil {
				_ = c.Exec("INSERT INTO t(a) VALUES ('1')")
			}
			_ = c.Close()
			if err != nil {
				continue // SQLite itself does not take it there
			}
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, sql := range []string{"SELECT count(b) FROM t", "SELECT count(*) FROM t WHERE " + call + " = 5"} {
				if name == "check" || name == "index" && !strings.Contains(sql, "WHERE") || name == "default" {
					continue
				}
				f, _ := Load(bytes.NewReader(b), int64(len(b)))
				if a, err := ask(t, f, sql); err == nil {
					t.Errorf("%s in a %s was called: %s", call, name, a.Rows)
				}
			}
			f, _ := Load(bytes.NewReader(b), int64(len(b)))
			if _, err := change(t, f, megabyte, "INSERT INTO t(a) VALUES ('11')"); err == nil && name != "column" {
				t.Errorf("%s in a %s was called by a change", call, name)
			}
		}
	}
}

func TestAllowed(t *testing.T) {
	f := made(t, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT UNIQUE)", "INSERT INTO t VALUES (1, 'x'), (2, 'y')",
		"CREATE VIRTUAL TABLE n USING fts5(x)", "INSERT INTO n VALUES ('the raven flies')", "PRAGMA user_version = 7",
		"ALTER TABLE t RENAME COLUMN b TO c", "ALTER TABLE t RENAME TO u", "ALTER TABLE u ADD COLUMN d",
		"ALTER TABLE u DROP COLUMN d", "ALTER TABLE u RENAME TO t", "CREATE VIEW v AS SELECT c FROM t")
	rows(t, f, `[["the raven flies"]]`, "SELECT x FROM n WHERE n MATCH 'raven' ORDER BY bm25(n)")
	rows(t, f, `[["the raven flies"]]`, "SELECT x FROM n('raven') ORDER BY rank")
	rows(t, f, `[[7]]`, "PRAGMA user_version")
	rows(t, f, `[[1]]`, "SELECT 1 FROM pragma_table_info('t') WHERE name = 'c'")
	rows(t, f, `[[1],[2],[3]]`, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3) SELECT i FROM n")
	rows(t, f, `[["a",1]]`, `SELECT key, value FROM json_each('{"a":1}')`)
	rows(t, f, `[["x"],["y"]]`, "SELECT c FROM v ORDER BY 1; -- the end")
	rows(t, f, `[["x"]]`, `SELECT c FROM t WHERE c LIKE ? ESCAPE '\'`, "X%")
	rows(t, f, `[["9007199254740993",9007199254740992,1.5,null,{"$blob":"AQI="},"Infinity"]]`,
		"SELECT 9007199254740993, 9007199254740992, 1.5, NULL, x'0102', 9e999")
	rows(t, f, `[[1,"a",{"$blob":"AA=="},null,2.5]]`, "SELECT ?, ?, ?, ?, ?", int64(1), "a", []byte{0}, nil, 2.5)
}

func TestQuery_OneStatementOnly(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)")
	for sql, want := range map[string]string{
		"SELECT 1; SELECT 2": Several, "SELECT 1; DELETE FROM t": Several, "SELECT 1; nonsense": Several, "": Several,
		"-- nothing": Several, "SELECT 1;;; ": "", "SELECT 1; /* c */ -- d": "", "SELECT 1\x00; DELETE FROM t": Wrong,
		"SELECT nothing": Wrong, "SELEC 1": Wrong, "SELECT 1 " + strings.Repeat(" ", maxStatement): TooLong,
		"SELECT ?": Params, "SELECT 1,2" + strings.Repeat(",1", 99): Columns,
	} {
		_, err := ask(t, f, sql)
		if want == "" && err != nil || want != "" && reason(err) != want {
			t.Errorf("%.40q: %v, want %q", sql, err, want)
		}
	}
	if _, err := ask(t, f, "SELECT 1", int64(1)); reason(err) != Params {
		t.Errorf("a value too many: %v", err)
	}
}

func TestQuery_Truncated(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)")
	const many = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) SELECT i%s FROM n"
	for _, c := range []struct {
		sql       string
		n         int64
		truncated bool
	}{
		{fmt.Sprintf(many, ""), MaxRows, false}, {fmt.Sprintf(many, ""), MaxRows + 1, true},
		{fmt.Sprintf(many, ", hex(zeroblob(400000))"), 9, false}, {fmt.Sprintf(many, ", hex(zeroblob(400000))"), 40, true},
		{fmt.Sprintf(many, ", zeroblob(900000)"), 40, true},
	} {
		a, err := ask(t, f, c.sql, c.n)
		if err != nil {
			t.Fatal(reason(err))
		}
		if a.Truncated != c.truncated || len(a.Rows) > MaxBytes {
			t.Errorf("%s with %d: truncated %v, %d bytes", c.sql, c.n, a.Truncated, len(a.Rows))
		}
		if n := strings.Count(a.Rows, "[") - 1; n > MaxRows || !c.truncated && int64(n) != c.n {
			t.Errorf("%s with %d: %d rows", c.sql, c.n, n)
		}
	}
}

func TestExec_OneTransaction_RollsBackOnError(t *testing.T) {
	f := made(t, "CREATE TABLE t(a UNIQUE)", "CREATE TABLE log(a)", "CREATE TRIGGER g AFTER INSERT ON t BEGIN INSERT INTO log VALUES (new.a); END")
	n, err := change(t, f, 64*megabyte, "INSERT INTO t VALUES (1), (2)", "CREATE INDEX i ON t(a)", "UPDATE t SET a = a + 10 WHERE a = 1")
	if err != nil || n != 3 {
		t.Fatalf("%d changed, %v", n, err)
	}
	_, err = change(t, f, 64*megabyte, "INSERT INTO t VALUES (5)", "INSERT INTO t VALUES (2)")
	var e *errs.Error
	if !errors.As(err, &e) || e.Details["reason"] != Constraint || e.Details["statement"] != 1 {
		t.Fatalf("the refusal: %v %v", err, e)
	}
	// The transaction was never ended, so closing took it back, also in the file that is thrown away.
	rows(t, f, "[[2],[11]]", "SELECT a FROM t ORDER BY a")
}

func TestExec_TooLarge(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)")
	_, err := change(t, f, megabyte, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100) INSERT INTO t SELECT randomblob(100000) FROM n")
	if reason(err) != "file_too_large" {
		t.Errorf("%v", err)
	}
}

func TestSchema(t *testing.T) {
	f := made(t, `CREATE TABLE "o'd""d"(id INTEGER PRIMARY KEY, name TEXT NOT NULL DEFAULT 'x', n)`,
		`CREATE UNIQUE INDEX byname ON "o'd""d"(name, lower(name))`, "CREATE VIEW v AS SELECT 1",
		"CREATE VIRTUAL TABLE z USING fts5(body)", "PRAGMA user_version = 3")
	d, err := OpenRead(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s, err := d.Schema(context.Background())
	if err != nil {
		t.Fatal(reason(err))
	}
	if s.UserVersion != 3 || len(s.Tables) != 2 || s.Tables[0].Name != `o'd"d` || s.Tables[1].Name != "z" {
		t.Fatalf("%+v", s)
	}
	c, x := s.Tables[0].Columns, s.Tables[0].Indexes
	if len(c) != 3 || c[0].PK != 1 || !c[1].NotNull || *c[1].Default != "'x'" || c[2].Default != nil || c[1].Type != "TEXT" {
		t.Errorf("columns %+v", c)
	}
	if len(x) != 1 || !x[0].Unique || len(x[0].Columns) != 2 || *x[0].Columns[0] != "name" || x[0].Columns[1] != nil {
		t.Errorf("indexes %+v", x)
	}
}

func TestRefs(t *testing.T) {
	f := made(t, `CREATE TABLE t(a, photo_ref, "x"" FROM q; --_REF")`, "INSERT INTO t VALUES ('no', 'fil_1', 'fil_2'), ('no', 'fil_1', 5), (1, 'bad', x'00')")
	d, err := OpenRead(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	keep := func(s string) bool { return strings.HasPrefix(s, "fil_") }
	got, err := d.Refs(context.Background(), 10, keep)
	if err != nil || len(got) != 2 {
		t.Errorf("%v %v", got, reason(err))
	}
	if got, err := d.Refs(context.Background(), 1, keep); err != nil || len(got) != 1 {
		t.Errorf("at most one: %v %v", got, err)
	}
}

func TestLoad(t *testing.T) {
	f := made(t, "CREATE TABLE t(a)", "INSERT INTO t VALUES (randomblob(200000))")
	whole, err := io.ReadAll(f.Reader())
	if err != nil || int64(len(whole)) != f.Size() {
		t.Fatal(err)
	}
	wal := bytes.Clone(whole)
	wal[18], wal[19] = 2, 2
	for name, b := range map[string][]byte{"as it is": whole, "used with a write-ahead log": wal} {
		g, err := Load(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(name, err)
		}
		rows(t, g, "[[200000]]", "SELECT length(a) FROM t")
		held := slices.Clone(g.pieces)
		g.Close()
		for _, p := range held {
			if len(bytes.Trim(p, "\x00")) > 0 {
				t.Fatal("clear text is left in memory after Close")
			}
		}
	}
	for name, b := range map[string][]byte{"empty": {}, "no table": bytes.Repeat([]byte("a"), 5000), "a header alone": whole[:100]} {
		if _, err := Load(bytes.NewReader(b), int64(len(b))); reason(err) != Damaged {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Load(bytes.NewReader(whole[:len(whole)-1]), int64(len(whole))); err == nil {
		t.Error("a body that ends early was taken")
	}
	if _, err := Load(bytes.NewReader(whole), int64(len(whole))-1); err == nil {
		t.Error("a body that is longer than it says was taken")
	}
}

// Files that somebody damaged: whatever is asked of them, the process lives and the answer is one of ours.
func TestDamagedFiles(t *testing.T) {
	f := made(t, "CREATE TABLE t(a INTEGER PRIMARY KEY, b)", "CREATE INDEX i ON t(b)", "CREATE VIRTUAL TABLE n USING fts5(x)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 500) INSERT INTO t SELECT i, hex(randomblob(20)) FROM n",
		"INSERT INTO n SELECT b FROM t")
	whole, _ := io.ReadAll(f.Reader())
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 300 {
		b := bytes.Clone(whole)
		for range 1 + r.IntN(40) {
			at := r.IntN(len(b))
			if i%2 == 0 {
				at = 16 + r.IntN(4096)
			}
			b[at] = byte(r.Uint32())
		}
		if i%5 == 0 {
			b = b[:512+r.IntN(len(b)-512)]
		}
		g, err := Load(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			continue
		}
		check := func(err error) {
			var e *errs.Error
			if err != nil && !errors.As(err, &e) {
				t.Fatalf("file %d: %v", i, err)
			}
		}
		for _, sql := range []string{"SELECT * FROM t", "SELECT b FROM t ORDER BY b", "SELECT * FROM n WHERE n MATCH 'a*'"} {
			_, err := askIn(t, g, 10*time.Second, sql)
			check(err)
		}
		if d, err := OpenRead(t.Context(), g); err == nil {
			_, err := d.Schema(t.Context())
			check(err)
			d.Close()
		}
		_, err = change(t, g, 64*megabyte, "INSERT INTO t(b) VALUES ('x')", "DELETE FROM t WHERE a < 100", "INSERT INTO n VALUES ('x')")
		check(err)
		g.Close()
	}
}

// What SQLite says quotes the statement, a name or a value. None of it goes on.
func TestErrorsSayNothing(t *testing.T) {
	f := made(t, "CREATE TABLE t(secretcolumn UNIQUE)", "INSERT INTO t VALUES ('secretvalue')")
	for _, sql := range []string{"SELECT secretvalue FROM t", "SELEC secretvalue", "SELECT secretvalue(1)", "ATTACH 'secretvalue' AS x",
		"SELECT json_extract('secretvalue', '$')", "SELECT * FROM secretvalue"} {
		_, err := ask(t, f, sql)
		var e *errs.Error
		if !errors.As(err, &e) || strings.Contains(fmt.Sprintf("%v %v %+v", err, errors.Unwrap(err), e.Details), "secret") {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if _, err := change(t, f, 64*megabyte, "INSERT INTO t VALUES ('secretvalue')"); strings.Contains(fmt.Sprintf("%+v", err), "secret") {
		t.Errorf("%+v", err)
	}
}
