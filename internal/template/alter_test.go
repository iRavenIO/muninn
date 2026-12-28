package template

import (
	"io"
	"strings"
	"testing"

	"github.com/iRavenIO/muninn/internal/domain"
	"github.com/iRavenIO/muninn/internal/sqlbox"
	"github.com/stretchr/testify/require"
)

func altered(t *testing.T, make []string, s domain.Step) (*string, error) {
	t.Helper()
	m := newMaker()
	made, err := makingOf(m, "tpl")(t.Context(), table("a.db", make...))
	require.NoError(t, err)
	defer made.Close()
	got, err := alteringOf(m, "tpl")(t.Context(), s, made.Body(), made.Size)
	if err != nil || got == nil {
		return nil, err
	}
	defer got.Close()
	b, err := io.ReadAll(got.Body())
	require.NoError(t, err)
	f, err := sqlbox.Load(strings.NewReader(string(b)), int64(len(b)))
	require.NoError(t, err)
	defer f.Close()
	d, err := sqlbox.OpenRead(t.Context(), f)
	require.NoError(t, err)
	defer d.Close()
	rows, err := d.Query(t.Context(), sqlbox.Stmt{SQL: "SELECT * FROM c ORDER BY 1"})
	require.NoError(t, err)
	defer rows.Rows.Close()
	out, err := io.ReadAll(rows.Rows.Reader())
	require.NoError(t, err)
	text := string(out)
	return &text, nil
}

func TestAlter_AddsAndKeeps(t *testing.T) {
	has := []string{"CREATE TABLE c (name TEXT)", "INSERT INTO c VALUES ('Ada')"}
	add := domain.Step{Step: domain.StepSQL, Path: "a.db", Statements: []string{"ALTER TABLE c ADD COLUMN phone TEXT"},
		Unless: "SELECT 1 FROM pragma_table_info('c') WHERE name = 'phone'"}
	got, err := altered(t, has, add)
	require.NoError(t, err)
	require.Equal(t, `[["Ada",null]]`, *got)
	got, err = altered(t, []string{"CREATE TABLE c (name TEXT, phone TEXT)"}, add)
	require.NoError(t, err)
	require.Nil(t, got, "its result is there: nothing is run")
}

// Nothing of a person's rows goes: not by the file's own rule that a row takes another's place, nor by its trigger.
func TestAlter_TakesNothingAway(t *testing.T) {
	insert := domain.Step{Step: domain.StepSQL, Path: "a.db", Unless: "SELECT 0 WHERE 0",
		Statements: []string{"INSERT INTO c VALUES (1, 'mine')"}}
	_, err := altered(t, []string{"CREATE TABLE c (id INTEGER PRIMARY KEY ON CONFLICT REPLACE, name TEXT)",
		"INSERT INTO c VALUES (1, 'theirs')"}, insert)
	require.Equal(t, "replaces_rows", detail(t, err, "sql_refused")["reason"])
	// The check of a template's tables refuses a trigger; a user's file may have one, so it is made directly here.
	f := sqlbox.New()
	defer f.Close()
	d, err := sqlbox.OpenWrite(t.Context(), f, 1<<20)
	require.NoError(t, err)
	_, err = d.Exec(t.Context(), []sqlbox.Stmt{{SQL: "CREATE TABLE c (id INTEGER, name TEXT)"}, {SQL: "INSERT INTO c VALUES (1, 'theirs')"},
		{SQL: "CREATE TRIGGER x AFTER INSERT ON c BEGIN DELETE FROM c; END"}})
	require.NoError(t, err)
	d.Close()
	got, err := alteringOf(newMaker(), "tpl")(t.Context(), insert, f.Reader(), f.Size())
	require.Error(t, err)
	require.Nil(t, got)
	for _, text := range []string{"DELETE FROM c", "DROP TABLE c"} {
		_, err = altered(t, []string{"CREATE TABLE c (name TEXT)"},
			domain.Step{Step: domain.StepSQL, Path: "a.db", Unless: "SELECT 0 WHERE 0", Statements: []string{text}})
		require.Error(t, err, "the run refuses it too: %s", text)
	}
}

func TestAlter_FullTextIndexTakesNewRows(t *testing.T) {
	got, err := altered(t, []string{"CREATE VIRTUAL TABLE c USING fts5(name)", "INSERT INTO c VALUES ('a')"},
		domain.Step{Step: domain.StepSQL, Path: "a.db", Unless: "SELECT 0 WHERE 0", Statements: []string{"INSERT INTO c VALUES ('b')"}})
	require.NoError(t, err)
	require.Equal(t, `[["a"],["b"]]`, *got)
}

func TestCheckNext_AgainstWhatIsThere(t *testing.T) {
	m := newMaker()
	first := [][]domain.Step{{table("a.db", "CREATE TABLE c (name TEXT)")}}
	add := func(path, text string) []domain.Step {
		return []domain.Step{{Step: domain.StepSQL, Path: path, Unless: "SELECT 0 WHERE 0", Statements: []string{text}}}
	}
	require.NoError(t, m.CheckNext(t.Context(), first, add("a.db", "ALTER TABLE c ADD COLUMN phone TEXT"), true))
	err := m.CheckNext(t.Context(), first, add("a.db", "ALTER TABLE d ADD COLUMN phone TEXT"), false)
	require.Error(t, err)
	require.Equal(t, "no_table_file", detail(t, m.CheckNext(t.Context(), first, add("b.db", "INSERT INTO c VALUES (1)"), false), "invalid_request")["reason"])
	moved := append([][]domain.Step{}, first[0], []domain.Step{{Step: domain.StepMove, From: "a.db", To: "data/a.db"}})
	require.NoError(t, m.CheckNext(t.Context(), moved, add("data/a.db", "INSERT INTO c VALUES ('x')"), false))
}

// Three ways in which a statement takes away, against SQLite itself.
func TestAlter_TakesNothingAway_AsSQLiteReadsIt(t *testing.T) {
	// made gives a file that was written with no rule at all, as a user's own file may be.
	made := func(statements ...string) *sqlbox.File {
		f := sqlbox.New()
		t.Cleanup(f.Close)
		d, err := sqlbox.OpenWrite(t.Context(), f, 1<<20)
		require.NoError(t, err)
		defer d.Close()
		for _, s := range statements {
			_, err = d.Exec(t.Context(), []sqlbox.Stmt{{SQL: s}})
			require.NoError(t, err, s)
		}
		return f
	}
	rows := func(f *sqlbox.File, q string) string {
		d, err := sqlbox.OpenRead(t.Context(), f)
		require.NoError(t, err)
		defer d.Close()
		got, err := d.Query(t.Context(), sqlbox.Stmt{SQL: q})
		require.NoError(t, err)
		defer got.Rows.Close()
		b, err := io.ReadAll(got.Rows.Reader())
		require.NoError(t, err)
		return string(b)
	}
	step := func(text string) domain.Step {
		return domain.Step{Step: domain.StepSQL, Path: "a.db", Unless: "SELECT 0 WHERE 0", Statements: []string{text}}
	}

	// 1. A command of a full text table without its own content is an INSERT, and SQLite takes the index away.
	const wipe = "INSERT INTO f(f) VALUES ('delete-all')"
	index := []string{"CREATE VIRTUAL TABLE f USING fts5(a, content='')", "INSERT INTO f(rowid, a) VALUES (1, 'word')"}
	const found = "SELECT rowid FROM f WHERE f MATCH 'word'"
	bare := made(index...)
	d, err := sqlbox.OpenAdding(t.Context(), bare, 1<<20)
	require.NoError(t, err)
	_, err = d.Exec(t.Context(), []sqlbox.Stmt{{SQL: wipe}})
	d.Close()
	require.NoError(t, err)
	require.Equal(t, "[]", rows(bare, found), "so the check of the text has to refuse it")
	got, err := alteringOf(newMaker(), "tpl")(t.Context(), step(wipe), bare.Reader(), bare.Size())
	require.Error(t, err)
	require.Nil(t, got)
	whole := made(index...)
	_, err = alteringOf(newMaker(), "tpl")(t.Context(), step(wipe), whole.Reader(), whole.Size())
	require.Equal(t, "full_text_command", detail(t, err, "sql_refused")["reason"])
	// In a table that is no full text table it is a row like any other.
	tag := made("CREATE TABLE tag (tag TEXT)")
	added, err := alteringOf(newMaker(), "tpl")(t.Context(), step("INSERT INTO tag(tag) VALUES ('a')"), tag.Reader(), tag.Size())
	require.NoError(t, err)
	added.Close()

	// 2. A table of the person's own whose name ends as a shadow table's does, and a trigger that deletes from it.
	for _, name := range []string{"contacts_data", "app_config", "plain"} {
		f := made("CREATE TABLE c (name TEXT)", "INSERT INTO c VALUES ('a')", "CREATE TABLE "+name+" (v)",
			"INSERT INTO "+name+" VALUES (1)", "CREATE TRIGGER x AFTER UPDATE ON c BEGIN DELETE FROM "+name+"; END")
		got, err := alteringOf(newMaker(), "tpl")(t.Context(), step("UPDATE c SET name = 'b'"), f.Reader(), f.Size())
		require.Equal(t, "trigger_deletes", detail(t, err, "sql_refused")["reason"], name)
		require.Nil(t, got)
		require.Equal(t, "[[1]]", rows(f, "SELECT v FROM "+name))
	}

	// 3. A byte order mark hides REPLACE from a reader that takes it for a sign; SQLite takes it for a space.
	mark := made("CREATE TABLE c (name TEXT UNIQUE ON CONFLICT \ufeffREPLACE, n)", "INSERT INTO c VALUES ('a', 1)",
		"INSERT INTO c VALUES ('a', 2)")
	require.Equal(t, "[[2]]", rows(mark, "SELECT n FROM c"), "SQLite replaced the row")
	_, err = alteringOf(newMaker(), "tpl")(t.Context(), step("INSERT INTO c VALUES ('a', 3)"), mark.Reader(), mark.Size())
	require.Equal(t, "replaces_rows", detail(t, err, "sql_refused")["reason"])
	// And a no-break space makes "ADD" part of a name: this drops a column.
	space := made("CREATE TABLE \"x\u00a0ADD\" (c, d)")
	d, err = sqlbox.OpenAdding(t.Context(), space, 1<<20)
	require.NoError(t, err)
	_, err = d.Exec(t.Context(), []sqlbox.Stmt{{SQL: "ALTER TABLE x\u00a0ADD DROP COLUMN c"}})
	d.Close()
	require.NoError(t, err)
	require.Error(t, domain.CheckSteps([]domain.Step{step("ALTER TABLE x\u00a0ADD DROP COLUMN c")}))
}

// Every way of writing a replacement is refused where it stands in the file, and a step after which a table has fewer
// rows fails whatever took them.
func TestAlter_ReplacesByNoRoute(t *testing.T) {
	step := domain.Step{Step: domain.StepSQL, Path: "a.db", Unless: "SELECT 0 WHERE 0", Statements: []string{"UPDATE c SET name = 'b'"}}
	run := func(statements ...string) string {
		f := sqlbox.New()
		t.Cleanup(f.Close)
		d, err := sqlbox.OpenWrite(t.Context(), f, 1<<20)
		require.NoError(t, err)
		for _, s := range statements {
			_, err = d.Exec(t.Context(), []sqlbox.Stmt{{SQL: s}})
			require.NoError(t, err, s)
		}
		d.Close()
		got, err := alteringOf(newMaker(), "tpl")(t.Context(), step, f.Reader(), f.Size())
		require.Nil(t, got, statements)
		return detail(t, err, "sql_refused")["reason"].(string)
	}
	require.Equal(t, "replaces_rows", run("CREATE TABLE c (name TEXT)", "CREATE TABLE o (id INTEGER PRIMARY KEY, v)",
		"INSERT INTO c VALUES ('a')", "INSERT INTO o VALUES (1, 'theirs')",
		"CREATE TRIGGER x AFTER UPDATE ON c BEGIN REPLACE INTO o VALUES (1, 'x'); END"))
	// An UPDATE OR IGNORE takes no row; rows that are moved away by a trigger are seen by their number.
	require.Equal(t, "rows_removed", run("CREATE TABLE c (name TEXT)", "INSERT INTO c VALUES ('a')",
		"CREATE VIRTUAL TABLE f USING fts5(a, content='')", "INSERT INTO f(rowid, a) VALUES (1, 'word')",
		"CREATE TRIGGER x AFTER UPDATE ON c BEGIN INSERT INTO f(f) VALUES ('delete-all'); END"))
}
