package data

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/space"
	"github.com/iRavenIO/odin/pkg/ids"
	"github.com/iRavenIO/odin/pkg/logx"
	"github.com/stretchr/testify/require"
)

const endless = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n"

func TestSQL_CreateExecQuery(t *testing.T) {
	w := newWorld(t)
	id := w.create("data/main.db", "CREATE TABLE t(a INTEGER PRIMARY KEY, b)", "INSERT INTO t(b) VALUES ('x')")
	got := w.post("me/sql/exec", map[string]any{"file": id, "base": 1, "statements": []any{
		map[string]any{"sql": "INSERT INTO t(b) VALUES (?), (?)", "params": []any{"y", map[string]any{"$blob": "AQI="}}},
		map[string]any{"sql": "UPDATE t SET b = ? WHERE a = ?", "params": []any{2.5, 1}}}})
	require.Equal(t, 200, got.status, "%s", got.body)
	m := got.json(t)
	require.EqualValues(t, 2, m["version"])
	require.EqualValues(t, 3, m["changed"])
	require.NotZero(t, m["commit"])
	require.Equal(t, `[[1,2.5],[2,"y"],[3,{"$blob":"AQI="}]]`, w.rows(id, "SELECT * FROM t"))
	for _, name := range []string{"data/main.db", "path:data/main.db"} {
		require.Equal(t, `[[3,"9223372036854775807",null]]`, w.rows(name, "SELECT count(*), 9223372036854775807, ? FROM t", nil))
	}
	// An older version is still there.
	got = w.post("me/sql/query", map[string]any{"file": id, "sql": "SELECT b FROM t", "version": 1})
	require.JSONEq(t, `{"columns":["b"],"rows":[["x"]],"truncated":false,"version":1}`, string(got.body))
	// The service `store` shows the same file, as a table.
	f := w.do(w.token, "GET", "me/files?kind=table", "").json(t)["files"].([]any)
	require.Len(t, f, 1)
	require.EqualValues(t, 2, f[0].(map[string]any)["version"])
}

func TestSQL_CreateEmpty(t *testing.T) {
	w := newWorld(t)
	id := w.create("empty.db")
	require.Equal(t, `[[0]]`, w.rows(id, "SELECT count(*) FROM sqlite_schema"))
	got := w.post("me/sql/create", map[string]any{"path": "empty.db"})
	require.Equal(t, 409, got.status)
	require.Equal(t, "version_conflict", got.said(t))
	require.Equal(t, "path_invalid dot_part", w.post("me/sql/create", map[string]any{"path": "../x.db"}).said(t))
	require.Equal(t, "sql_refused wrong", w.post("me/sql/create", map[string]any{"path": "y.db", "statements": list("nonsense")}).said(t))
}

func TestExec_OldBase_409(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	require.Equal(t, 200, w.exec(id, 1, "INSERT INTO t VALUES (1)").status)
	before := len(w.mem.objects)
	got := w.exec(id, 1, "INSERT INTO t VALUES (2)")
	require.Equal(t, 409, got.status)
	require.Contains(t, string(got.body), `"version":2`)
	require.Equal(t, 409, w.exec(id, 3, "INSERT INTO t VALUES (2)").status)
	require.Len(t, w.mem.objects, before)

	// Of many at once from one base, one is taken.
	var all sync.WaitGroup
	var mu sync.Mutex
	took := map[int]int{}
	for range 3 {
		all.Go(func() {
			got := w.exec(id, 2, "INSERT INTO t VALUES (3)")
			mu.Lock()
			defer mu.Unlock()
			took[got.status]++
		})
	}
	all.Wait()
	require.Equal(t, map[int]int{200: 1, 409: 2}, took)
	require.Equal(t, "[[2]]", w.rows(id, "SELECT count(*) FROM t"))
}

func TestExec_OneTransaction_RollsBackOnError(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a UNIQUE)")
	got := w.exec(id, 1, "INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (1)")
	require.Equal(t, "sql_refused constraint", got.said(t))
	require.Contains(t, string(got.body), `"statement":1`)
	require.Equal(t, "[[0]]", w.rows(id, "SELECT count(*) FROM t"))
	require.Equal(t, 200, w.exec(id, 1, "INSERT INTO t VALUES (1)").status, "the version is still the first")
}

func TestExec_TooLarge_413(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)", "INSERT INTO t VALUES (randomblob(300000))")
	w.h.TableBytes = func() int64 { return 1 << 20 }
	got := w.exec(id, 1, "INSERT INTO t VALUES (randomblob(900000))")
	require.Equal(t, 413, got.status)
	require.Equal(t, "file_too_large", got.said(t))
	w.h.TableBytes = func() int64 { return 1 << 10 }
	for _, got := range []answer{w.query(id, "SELECT 1"), w.exec(id, 1, "DELETE FROM t"), w.do(w.token, "GET", "me/sql/schema?file="+id, "")} {
		require.Equal(t, 413, got.status)
	}
}

func TestQuery_Timeout_408(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	short := func() time.Duration { return 50 * time.Millisecond }
	w.h.QueryTime, w.h.ExecTime = short, short
	got := w.query(id, endless)
	require.Equal(t, 408, got.status)
	require.Equal(t, "sql_timeout", got.said(t))
	got = w.exec(id, 1, "INSERT INTO t "+endless)
	require.Equal(t, 408, got.status)
	require.Zero(t, w.h.room.used())
}

func TestQuery_Truncated(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db")
	got := w.query(id, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT i FROM n").json(t)
	require.Equal(t, true, got["truncated"])
	require.Len(t, got["rows"], 10_000)
}

func TestQuery_Refused(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	for sql, want := range map[string]string{
		"SELECT 1; SELECT 2": "several", "DELETE FROM t": "not_allowed", "ATTACH 'x' AS y": "not_allowed", "SELECT ?": "params",
	} {
		got := w.query(id, sql)
		require.Equal(t, 400, got.status)
		require.Equal(t, "sql_refused "+want, got.said(t), sql)
	}
	for _, body := range []string{
		`{}`, `{"file":"a.db"}`, `{"file":"a.db","sql":"SELECT ?","params":[true]}`, `{"file":"a.db","sql":"SELECT ?","params":[[1]]}`,
		`{"file":"a.db","sql":"SELECT ?","params":[{"$blob":"*"}]}`, `{"file":"a.db","sql":"SELECT ?","params":[{"$blob":"AA==","x":1}]}`,
		`{"file":"a.db","sql":"SELECT 1","version":-1}`, `{"file":"a.db","sql":"SELECT 1","more":1}`,
	} {
		got := w.do(w.token, "POST", "me/sql/query", body)
		require.Equal(t, 400, got.status, body)
		require.Equal(t, "invalid_request", got.said(t), body)
	}
	require.Equal(t, "invalid_request", w.exec(id, 1).said(t))
	many := make([]string, 101)
	for i := range many {
		many[i] = "SELECT 1"
	}
	require.Equal(t, "invalid_request", w.exec(id, 1, many...).said(t))
}

func TestQuery_NotATable(t *testing.T) {
	w := newWorld(t)
	require.Equal(t, 201, w.do(w.token, "PUT", "me/files/path:note.md", "# a", "odin-base", "0").status)
	require.Equal(t, "sql_refused not_a_table", w.query("note.md", "SELECT 1").said(t))
	require.Equal(t, 201, w.do(w.token, "PUT", "me/files/path:bad.db", "nothing", "odin-base", "0", "odin-kind", "table").status)
	require.Equal(t, "sql_refused damaged", w.query("bad.db", "SELECT 1").said(t))
	require.Equal(t, "sql_refused damaged", w.exec("bad.db", 1, "SELECT 1").said(t))
}

func TestSchema(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'x')", "CREATE UNIQUE INDEX i ON t(b)", "PRAGMA user_version = 4")
	got := w.do(w.token, "GET", "me/sql/schema?file="+id, "")
	require.Equal(t, 200, got.status, "%s", got.body)
	require.JSONEq(t, `{"tables":[{"name":"t","columns":[{"name":"a","type":"INTEGER","notnull":false,"pk":1,"default":null},
		{"name":"b","type":"TEXT","notnull":true,"pk":0,"default":"'x'"}],"indexes":[{"name":"i","unique":true,"columns":["b"]}]}],"user_version":4}`, string(got.body))
	require.Equal(t, 200, w.do(w.token, "GET", "me/sql/schema?file=a.db&version=1", "").status)
	require.Equal(t, 404, w.do(w.token, "GET", "me/sql/schema?file=a.db&version=9", "").status)
	require.Equal(t, 400, w.do(w.token, "GET", "me/sql/schema?file=a.db&version=x", "").status)
}

// What the caller may not see and what is not there get one answer.
func TestSQL_WhoMay(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	body := `{"file":"` + id + `","sql":"SELECT 1"}`
	exec := `{"file":"` + id + `","base":1,"statements":[{"sql":"DELETE FROM t"}]}`
	stranger := ids.New("usr")
	w.issuer.User(t, stranger, nil)
	other := w.issuer.Token(t, map[string]any{"sub": stranger})
	there, none := w.do(other, "POST", w.user+"/sql/query", body), w.do(other, "POST", ids.New("usr")+"/sql/query", body)
	require.GreaterOrEqual(t, there.status, 400)
	require.Equal(t, none.status, there.status)
	require.Equal(t, none.said(t), there.said(t))
	require.Equal(t, 404, w.do(other, "POST", "me/sql/query", body).status, "a file of another space")
	require.Equal(t, 401, w.do("x", "POST", "me/sql/query", body).status)
	require.Equal(t, "file_not_found", w.query("none.db", "SELECT 1").said(t))
	require.Equal(t, "file_not_found", w.exec("none.db", 1, "SELECT 1").said(t))

	// A member reads, and it is recorded, without a word of the statement. A member never writes a user's space.
	owner := w.member("owner")
	require.Equal(t, 200, w.do(owner, "POST", w.user+"/sql/query", body).status)
	require.GreaterOrEqual(t, w.do(owner, "POST", w.user+"/sql/exec", exec).status, 400)
	require.GreaterOrEqual(t, w.do(w.member("reader"), "POST", w.user+"/sql/query", body).status, 400)
	record := w.do(w.token, "GET", "me/access", "")
	require.Contains(t, string(record.body), id)
	require.Contains(t, string(record.body), "sql/query")
	require.NotContains(t, string(record.body), "SELECT")
	w.mode = "never"
	require.GreaterOrEqual(t, w.do(owner, "POST", w.user+"/sql/query", body).status, 400)
}

func TestRefColumns_BecomeReferences(t *testing.T) {
	w := newWorld(t)
	photo := w.create("photo.db")
	gone := w.create("gone.db")
	require.Equal(t, 200, w.do(w.token, "DELETE", "me/files/"+gone, "", "odin-base", "1").status)
	id := w.create("a.db", "CREATE TABLE t(name, photo_ref)", "INSERT INTO t VALUES ('a', '"+photo+"'), ('b', 'no file'), ('c', '"+gone+"'), ('"+gone+"', NULL)")
	to := func() []any { return w.do(w.token, "GET", "me/refs/"+id+"/out", "").json(t)["refs"].([]any) }
	require.Len(t, to(), 1)
	require.Equal(t, "stated", to()[0].(map[string]any)["how"])
	require.Equal(t, photo, to()[0].(map[string]any)["file"].(map[string]any)["id"])

	// One of another space is taken when the writer may read it, and is not said to be there when not.
	open, closed := ids.New("spc"), ids.New("spc")
	w.shared[open] = domain.SharedSpace{ID: open, Name: "open", Everyone: true}
	w.shared[closed] = domain.SharedSpace{ID: closed, Name: "closed", Read: []string{"grp_a"}}
	there := func(in string) string {
		sid, err := space.NewID(w.issuer.Tenant, in)
		require.NoError(t, err)
		_, err = w.h.Gate.Creator.Create(t.Context(), sid)
		require.NoError(t, err)
		got := w.do(w.member("developer"), "POST", in+"/sql/create", `{"path":"b.db"}`)
		require.Equal(t, 201, got.status, "%s", got.body)
		return "odin-file://" + in + "/" + got.json(t)["file"].(map[string]any)["id"].(string)
	}
	seen, hidden := there(open), there(closed)
	own := "odin-file://" + w.user + "/" + photo // the same space by its name
	got := w.post("me/sql/exec", map[string]any{"file": id, "base": 1, "statements": list("DELETE FROM t",
		"INSERT INTO t VALUES (1, '"+seen+"'), (2, '"+hidden+"'), (3, 'odin-file://"+open+"/"+photo+"'), (4, '"+own+"'), (5, '"+photo+"')")})
	require.Equal(t, 200, got.status, "%s", got.body)
	require.Len(t, to(), 2)
	require.NotContains(t, string(got.body), "ref")
}

// A version of a file of the same space, by the name of the space: the reference is to the file, as for any that is
// stated, and there is none when the version is not there.
func TestRefColumns_VersionOfThisSpace(t *testing.T) {
	w := newWorld(t)
	photo, other := w.create("photo.db"), w.create("other.db")
	here := "odin-file://" + w.user + "/"
	id := w.create("a.db", "CREATE TABLE t(photo_ref)", "INSERT INTO t VALUES ('"+here+photo+"@1'), ('"+here+other+"@9')")
	to := w.do(w.token, "GET", "me/refs/"+id+"/out", "").json(t)["refs"].([]any)
	require.Len(t, to, 1)
	require.Equal(t, photo, to[0].(map[string]any)["file"].(map[string]any)["id"])
}

func TestExec_IdempotencyKey(t *testing.T) {
	w := newWorld(t)
	id := w.create("a.db", "CREATE TABLE t(a)")
	body := map[string]any{"file": id, "base": 1, "statements": list("INSERT INTO t VALUES (random())")}
	a := w.post("me/sql/exec", body, "Idempotency-Key", "k1")
	b := w.post("me/sql/exec", body, "Idempotency-Key", "k1")
	require.Equal(t, 200, a.status, "%s", a.body)
	require.Equal(t, a, b)
	require.Equal(t, "[[1]]", w.rows(id, "SELECT count(*) FROM t"))
}

// The file lies in memory only as long as the request, whatever its end is; and nothing of it is on a disk.
func TestWorkFile_GoneAfterUse(t *testing.T) {
	w := newWorld(t)
	folder := t.TempDir()
	t.Setenv("TMPDIR", folder)
	t.Chdir(folder)
	id := w.create("a.db", "CREATE TABLE t(a)", "INSERT INTO t VALUES ('secretvalue')")
	w.query(id, "SELECT * FROM t")
	w.query(id, "SELECT nonsense")
	w.query(id, "SELECT "+strings.TrimSuffix(strings.Repeat("randomblob(900000), ", 60), ", "))
	w.exec(id, 1, "INSERT INTO t VALUES (1)", "INSERT INTO nothing VALUES (1)")
	w.exec(id, 1, "INSERT INTO t VALUES (1)")
	w.h.opened = func() { panic("a fault") }
	require.Equal(t, 500, w.query(id, "SELECT 1").status)
	require.Zero(t, w.h.room.used())
	left, err := folderNames(folder)
	require.NoError(t, err)
	require.Empty(t, left)
}

// No statement, name or value is in a log.
func TestSQL_LogsSayNothing(t *testing.T) {
	var b bytes.Buffer
	logx.Setup(&b, "data", true)
	defer logx.Setup(os.Stdout, "", false)
	w := newWorld(t)
	id := w.create("secretname.db", "CREATE TABLE secrettable(a UNIQUE)", "INSERT INTO secrettable VALUES ('secretvalue')")
	for _, sql := range []string{"SELECT secretcolumn FROM t", "SELECT secretvalue(", "ATTACH 'secret' AS s",
		"SELECT " + strings.TrimSuffix(strings.Repeat("randomblob(900000) || 'secret', ", 60), ", ")} {
		require.NotContains(t, string(w.query(id, sql).body), "secret")
	}
	require.NotContains(t, string(w.exec(id, 1, "INSERT INTO secrettable VALUES ('secretvalue')").body), "secret")
	require.Contains(t, b.String(), "sql/exec", "the log is looked at")
	require.NotContains(t, b.String(), "secret")
}

// Statements share the memory of the process: what has no room waits, and is told so if it waits too long.
func TestRoom(t *testing.T) {
	r := &room{patience: time.Hour}
	total := func() int64 { return 100 }
	ctx := t.Context()
	a, err := take(r, ctx, "a", 60, total)
	require.NoError(t, err)
	b, err := take(r, ctx, "b", 40, total)
	require.NoError(t, err)
	got := make(chan int, 2)
	var all sync.WaitGroup
	all.Go(func() {
		c, err := take(r, ctx, "c", 90, total)
		if err == nil {
			got <- 1
			c.end()
		}
	})
	require.Eventually(t, func() bool { return r.waits() == 1 }, time.Minute, time.Millisecond)
	// Who comes later does not pass: a large one would else wait for ever.
	all.Go(func() {
		d, err := take(r, ctx, "d", 20, total)
		if err == nil {
			got <- 2
			d.end()
		}
	})
	require.Eventually(t, func() bool { return r.waits() == 2 }, time.Minute, time.Millisecond)
	a.keep(15)
	require.Empty(t, got)
	b.end()
	b.end()
	require.Empty(t, got)
	a.end()
	all.Wait()
	require.Equal(t, 1, <-got)
	require.Zero(t, r.used())

	// Larger than all there is: alone.
	big, err := take(r, ctx, "a", 1000, total)
	require.NoError(t, err)
	r.patience = time.Millisecond
	_, err = take(r, ctx, "b", 1, total)
	require.ErrorContains(t, err, "store_unavailable")
	r.patience = time.Hour
	gone, stop := context.WithCancel(ctx)
	stop()
	_, err = take(r, gone, "b", 1, total)
	require.ErrorIs(t, err, context.Canceled)
	big.end()
	require.Zero(t, r.waits())

	// One caller alone does not take all of it.
	for range atOnce {
		_, err := take(r, ctx, "a", 1, total)
		require.NoError(t, err)
	}
	_, err = take(r, ctx, "a", 1, total)
	require.ErrorContains(t, err, "rate_limited")
	_, err = take(r, ctx, "b", 1, total)
	require.NoError(t, err)
}
