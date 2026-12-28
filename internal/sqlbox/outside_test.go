package sqlbox

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	"github.com/stretchr/testify/require"

	"github.com/iRavenIO/odin/pkg/errs"
	"github.com/iRavenIO/odin/pkg/logx"
)

// outside is a file that somebody made elsewhere, without any of our bounds.
func outside(t *testing.T, list ...string) *File {
	t.Helper()
	path := t.TempDir() + "/x.db"
	c, err := sqlite3.Open("file:" + path)
	require.NoError(t, err)
	require.NoError(t, fts5.Register(c))
	for _, s := range list {
		require.NoError(t, c.Exec(s), "%.100s", s)
	}
	require.NoError(t, c.Close())
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	f, err := Load(bytes.NewReader(b), int64(len(b)))
	require.NoError(t, err)
	t.Cleanup(f.Close)
	return f
}

// schemaRow puts a line into the schema that SQLite itself would not take.
func schemaRow(kind, name, sql string) []string {
	return []string{"PRAGMA writable_schema = 1", "INSERT INTO sqlite_schema VALUES ('" + kind + "', '" + name + "', '" + name +
		"', 0, '" + strings.ReplaceAll(sql, "'", "''") + "')"}
}

// latest is how late after its time a statement may end here. The README of this package says a second; this is ten
// times that, as the test shows that a statement is stopped and not how fast the machine is.
const latest = 10 * time.Second

// onTime runs a statement until it once ended within latest after its time. A busy machine can make one run late, and
// a statement that nothing ends is late every time.
func onTime(t *testing.T, given time.Duration, run func() error) (end string) {
	t.Helper()
	var took time.Duration
	for range 3 {
		from := time.Now()
		err := run()
		took = time.Since(from)
		end = "answered"
		if err != nil {
			end = reason(err)
		}
		t.Logf("%s after %s", end, took.Round(time.Millisecond))
		if strings.HasPrefix(end, "not one") {
			t.Errorf("%v", err)
		}
		if took <= given+latest {
			return end
		}
	}
	t.Errorf("ended %s after its time", took-given)
	return end
}

// FTS5 weighs hits against words for each row, in one step of SQLite: only what ends it from outside ends it in time.
func TestLate_RankOfAFileFromOutside(t *testing.T) {
	const fill = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d) INSERT INTO n(rowid, x) SELECT i, replace(printf('%%.*c', 250000, 'x'), 'x', 'a ') FROM n"
	for name, f := range map[string]*File{
		"ordinary pages": outside(t, "CREATE VIRTUAL TABLE n USING fts5(x, content='')", fmt.Sprintf(fill, 20)),
		"large pages": outside(t, "PRAGMA page_size = 65536", "CREATE VIRTUAL TABLE n USING fts5(x, content='')",
			"INSERT INTO n(n, rank) VALUES ('pgsz', 65000)", fmt.Sprintf(fill, 60), "INSERT INTO n(n) VALUES ('optimize')"),
	} {
		t.Run(name, func(t *testing.T) {
			const given = 300 * time.Millisecond
			end := onTime(t, given, func() error {
				_, err := askIn(t, f, given, "SELECT count(*) FROM (SELECT rank AS r FROM n WHERE n MATCH ?) WHERE r < 5", "a"+strings.Repeat(" OR b", 2000))
				return err
			})
			require.Equal(t, "sql_timeout", end)
			// What was cut off took nothing with it.
			rows(t, f, "[[1]]", "SELECT 1")
		})
	}
}

// No virtual table but one of FTS5 is reached, however it came into the file.
func TestModulesOfAFile(t *testing.T) {
	for _, module := range []string{"fts5vocab(n, row)", "generate_series", "dbstat", "sqlite_dbpage", "sqlite_stmt", "bytecode",
		"rtree(a, b, c)", "json_each", "pragma_database_list"} {
		t.Run(module, func(t *testing.T) {
			f := outside(t, append([]string{"CREATE VIRTUAL TABLE n USING fts5(x)", "INSERT INTO n VALUES ('hello')", "CREATE TABLE z(a, b_ref)",
				"INSERT INTO z VALUES (1, 'x')"}, schemaRow("table", "x", "CREATE VIRTUAL TABLE x USING "+module)...)...)
			for _, sql := range []string{"SELECT * FROM x", "SELECT count(*) FROM x", "SELECT * FROM x('a')"} {
				a, err := ask(t, f, sql)
				require.Error(t, err, "%s answered %s", sql, a.Rows)
				require.Contains(t, []string{NotAllowed, Wrong}, reason(err))
			}
			// The rest of the file is as good as any.
			rows(t, f, `[["hello"]]`, "SELECT x FROM n WHERE n MATCH 'hello'")
			d, err := OpenRead(t.Context(), f)
			require.NoError(t, err)
			defer d.Close()
			s, err := d.Schema(t.Context())
			require.NoError(t, err)
			require.Len(t, s.Tables, 3)
			require.Equal(t, "x", s.Tables[1].Name)
			require.Empty(t, s.Tables[1].Columns)
			require.Len(t, s.Tables[2].Columns, 2)
			got, err := d.Refs(t.Context(), 10, func(string) bool { return true })
			require.NoError(t, err)
			require.Equal(t, []string{"x"}, got)
		})
	}
}

// A text too long for a statement is no reference, and no reason to refuse a change that does not touch it.
func TestRefs_LongText(t *testing.T) {
	long := "CREATE TABLE y(\"" + strings.Repeat("n", 60_000) + "_ref\")"
	f := outside(t, "CREATE TABLE z(a, b_ref)", "INSERT INTO z VALUES (1, printf('%.*c', 2000000, 'x')), (2, 'x'), (3, zeroblob(2000000))",
		"CREATE TABLE i(b_ref)", "INSERT INTO i SELECT b_ref FROM z", "CREATE INDEX j ON i(b_ref)", long)
	d, err := OpenWrite(t.Context(), f, 64*megabyte)
	require.NoError(t, err)
	defer d.Close()
	_, err = d.Exec(t.Context(), []Stmt{{SQL: "INSERT INTO z VALUES (4, 'y')"}})
	require.NoError(t, err)
	got, err := d.Refs(t.Context(), 10, func(string) bool { return true })
	require.NoError(t, err, reason(err))
	require.ElementsMatch(t, []string{"x", "y"}, got)
}

// A schema can say one long name again and again.
func TestSchema_TooMuch(t *testing.T) {
	name := strings.Repeat("\x01", 90_000)
	list := []string{"CREATE TABLE t(\"" + name + "\")"}
	for i := range 100 {
		list = append(list, fmt.Sprintf("CREATE INDEX i%d ON t(\"%s\")", i, name))
	}
	d, err := OpenRead(t.Context(), outside(t, list...))
	require.NoError(t, err)
	defer d.Close()
	_, err = d.Schema(t.Context())
	require.Equal(t, Stopped, reason(err))
}

// Every end of a connection gives back all that it held.
func TestConnections_GiveMemoryBack(t *testing.T) {
	f := made(t, "CREATE TABLE t(a UNIQUE)", "INSERT INTO t VALUES (1)")
	start := resident(t)
	many := strings.TrimSuffix(strings.Repeat("randomblob(900000), ", 20), ", ")
	for i := range 300 {
		for sql, want := range map[string]string{"SELECT 1 GROUP BY " + many: Stopped, "SELECT nothing": Wrong, "SELECT a FROM t": ""} {
			if _, err := ask(t, f, sql); want != "" && reason(err) != want || want == "" && err != nil {
				t.Fatalf("%.40s: %v", sql, err)
			}
		}
		if i%10 == 0 {
			_, err := askIn(t, f, 10*time.Millisecond, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n")
			require.Equal(t, "sql_timeout", reason(err))
		}
	}
	grown := resident(t) - start
	t.Logf("%d MB more", grown>>20)
	require.Less(t, grown, int64(200<<20), "one connection takes at most %d MB", ReadNeed(f.Size())>>20)
}

func copyOf(t *testing.T, f *File) *File {
	t.Helper()
	g, err := Load(f.Reader(), f.Size())
	require.NoError(t, err)
	t.Cleanup(g.Close)
	return g
}

// A schema is read before any statement runs, under the same time.
func TestLate_LargeSchema(t *testing.T) {
	for name, body := range map[string]string{
		"long lists": "SELECT 1 IN (1" + strings.Repeat(",1", 45_000) + ")",
		"short":      "SELECT 1",
	} {
		t.Run(name, func(t *testing.T) {
			f := outside(t, "PRAGMA page_size = 65536", "PRAGMA writable_schema = 1", fmt.Sprintf(
				"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d) INSERT INTO sqlite_schema SELECT 'view', 'v' || i, 'v' || i, 0, 'CREATE VIEW v' || i || ' AS %s' FROM n",
				40_000_000/(len(body)+100), body))
			t.Logf("%d MB", f.Size()>>20)
			const given = 100 * time.Millisecond
			onTime(t, given, func() error {
				_, err := askIn(t, f, given, "SELECT count(*) FROM v1")
				return err
			})
		})
	}
}

// A fault of ours is no mistake of the caller, and it is logged without a word of the statement.
func TestFaultsOfOurs(t *testing.T) {
	d := &DB{layer: &layer{table: &file{}}}
	for _, err := range []error{errors.New("secret words"), fault(errors.New("secret words")), fault(sqlite3.MISUSE)} {
		log := logged(t, func() { err = d.told(t.Context(), err) })
		var e *errs.Error
		require.NotErrorAs(t, err, &e)
		require.NotContains(t, err.Error(), "secret")
		require.Contains(t, log, `"msg":"muninn.sql.fault"`)
		require.NotContains(t, log, "secret")
	}
	// What the file or the statement is at fault for stays that.
	for code, want := range map[sqlite3.ErrorCode]string{sqlite3.NOMEM: Stopped, sqlite3.CORRUPT: Damaged, sqlite3.NOTADB: Damaged, sqlite3.ERROR: Damaged} {
		require.Equal(t, want, reason(d.told(t.Context(), fault(code))))
	}
}

// A setup that failed once is tried again.
func TestUnnamed_AskedAgain(t *testing.T) {
	has.Lock()
	was := has.unnamed
	has.unnamed = nil
	has.Unlock()
	defer func() { has.Lock(); has.unnamed = was; has.Unlock() }()
	no, err := unnamedOnes()
	require.NoError(t, err)
	require.NotEmpty(t, no.modules)
}

func logged(t *testing.T, f func()) string {
	t.Helper()
	was := slog.Default()
	defer slog.SetDefault(was)
	var b bytes.Buffer
	logx.Setup(&b, "muninn", true)
	f()
	return b.String()
}
