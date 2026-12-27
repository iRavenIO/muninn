package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSteps_Validate_sql(t *testing.T) {
	add := Step{Step: StepSQL, Path: "data/main.db", Statements: []string{"ALTER TABLE c ADD COLUMN phone TEXT"}, Unless: "SELECT 1"}
	require.NoError(t, CheckSteps([]Step{add, add}))
	for name, change := range map[string]func(*Step){
		"not a table file": func(s *Step) { s.Path = "notes/a.md" },
		"no statements":    func(s *Step) { s.Statements = nil },
		"a note's field":   func(s *Step) { s.Text = "x" },
		"a move's field":   func(s *Step) { s.To = "x" },
		"reserved":         func(s *Step) { s.Path = ".muninn/x.db" },
	} {
		s := add
		change(&s)
		require.Error(t, CheckSteps([]Step{s}), name)
	}
	table := Step{Step: StepTable, Path: "data/main.db", Statements: []string{"CREATE TABLE c (a)"}}
	require.Error(t, CheckSteps([]Step{table, add}), "a file is made or altered, not both in one version")
}

func TestSteps_Validate_move(t *testing.T) {
	require.NoError(t, CheckSteps([]Step{{Step: StepMove, From: "old", To: "new"}}))
	for _, s := range []Step{{Step: StepMove, From: "old"}, {Step: StepMove, From: "old", To: "old/in"},
		{Step: StepMove, From: "Old", To: "old"}, {Step: StepMove, From: "a", To: ".muninn/a"}, {Step: StepMove, From: ".muninn", To: "a"},
		{Step: StepMove, Path: "a", From: "a", To: "b"}} {
		require.Error(t, CheckSteps([]Step{s}), "%+v", s)
	}
	require.Error(t, CheckSteps([]Step{{Step: StepMove, From: "a", To: "b"}, {Step: StepMove, From: "b", To: "c"}}))
	require.Error(t, CheckSteps([]Step{noteAt("b/x.md"), {Step: StepMove, From: "a", To: "b"}}))
}

func TestSql_DropAndDeleteRefused(t *testing.T) {
	for _, text := range []string{"DROP TABLE c", "delete from c", " /* x */ Drop index i", "-- x\nDELETE FROM c",
		"ALTER TABLE c DROP COLUMN a", "ALTER TABLE c RENAME TO d", "ALTER TABLE c RENAME COLUMN a TO b",
		"INSERT OR REPLACE INTO c VALUES (1)", "REPLACE INTO c VALUES (1)", "UPDATE OR REPLACE c SET a = 1",
		"CREATE TABLE d (a UNIQUE ON CONFLICT REPLACE)", "CREATE TRIGGER t AFTER INSERT ON c BEGIN DELETE FROM c; END",
		"UPDATE c SET a = 1; DELETE FROM c", "CREATE TABLE d (a); DROP TABLE c", "WITH x AS (SELECT 1) DELETE FROM c",
		"PRAGMA writable_schema = 1", "ATTACH 'x' AS y", "VACUUM", ""} {
		reason, _ := CheckStatement(text)
		require.NotEmpty(t, reason, text)
	}
	for _, text := range []string{"ALTER TABLE c ADD COLUMN p TEXT", `ALTER TABLE main."my table" ADD p`, "INSERT INTO c VALUES ('drop; or replace');",
		"UPDATE c SET a = 'DELETE'", "CREATE INDEX i ON c (a)", "INSERT OR IGNORE INTO c VALUES (replace('a', 'a', 'b'))"} {
		reason, _ := CheckStatement(text)
		require.Empty(t, reason, text)
	}
}

func TestSql_NeedsUnlessOrIfNotExists(t *testing.T) {
	step := func(unless string, statements ...string) []Step {
		return []Step{{Step: StepSQL, Path: "a.db", Statements: statements, Unless: unless}}
	}
	require.NoError(t, CheckSteps(step("", "CREATE TABLE IF NOT EXISTS d (a)", "create index if not exists i on d (a)")))
	for _, text := range []string{"CREATE TABLE d (a)", "ALTER TABLE c ADD p", "INSERT INTO c VALUES (1)", "UPDATE c SET a = 1"} {
		require.Error(t, CheckSteps(step("", text)), text)
		require.NoError(t, CheckSteps(step("SELECT 1", text)), text)
	}
}

func TestSteps_Validate_folder(t *testing.T) {
	require.NoError(t, CheckSteps([]Step{{Step: StepFolder, Path: "a/b"}}))
	require.Error(t, CheckSteps([]Step{{Step: StepFolder, Path: ".muninn"}}))
	require.Error(t, CheckSteps([]Step{{Step: StepFolder, Path: "a", Unless: "SELECT 1"}}))
}

func TestSteps_Validate_note(t *testing.T) {
	require.NoError(t, CheckSteps([]Step{noteAt("a.md")}))
	require.Error(t, CheckSteps([]Step{noteAt("a.txt")}))
	require.Error(t, CheckSteps([]Step{{Step: StepNote, Path: "a.md", From: "b"}}))
}

func TestSteps_Validate_table(t *testing.T) {
	ok := Step{Step: StepTable, Path: "a.db", Statements: []string{"CREATE TABLE c (a)"}}
	require.NoError(t, CheckSteps([]Step{ok}))
	for _, s := range []Step{{Step: StepTable, Path: "a.md", Statements: ok.Statements}, {Step: StepTable, Path: "a.db"},
		{Step: StepTable, Path: "a.db", Statements: ok.Statements, To: "x"}} {
		require.Error(t, CheckSteps([]Step{s}), "%+v", s)
	}
}

func TestSteps_Validate_collection(t *testing.T) {
	require.NoError(t, CheckSteps([]Step{{Step: StepCollection, Path: "docs", Dimension: 3}}))
	require.Error(t, CheckSteps([]Step{{Step: StepCollection, Path: "docs"}}))
	require.Error(t, CheckSteps([]Step{{Step: StepCollection, Path: "docs", Dimension: 3, Statements: []string{"x"}}}))
}

// A statement is split as SQLite splits it, and in a template only plain characters stand outside quotes.
func TestSql_ReadAsSQLiteReadsIt(t *testing.T) {
	require.True(t, Replaces(Words("CREATE TABLE a (b UNIQUE ON CONFLICT \ufeffREPLACE)")), "a byte order mark is a space")
	require.Equal(t, []string{"ALTER", "TABLE", "X\u00a0ADD", "DROP"}, Words("ALTER TABLE x\u00a0ADD DROP"), "a no-break space is a letter")
	for text, want := range map[string]string{
		"ALTER TABLE x\u00a0ADD DROP COLUMN c":           "character_not_allowed",
		"CREATE TABLE IF NOT EXISTS a (\u00e9)":          "character_not_allowed",
		"CREATE TABLE IF NOT EXISTS a (b)\ufeff":         "character_not_allowed",
		"CREATE TABLE IF NOT EXISTS a (\"\u00e9\", [ü])": "",
		"INSERT INTO f(a, b) VALUES ('f', 'f')":          "",
		"/*/ x */ UPDATE a SET b = 1":                    "",
		"UPDATE a SET b = 1 /* */*/":                     "",
	} {
		reason, _ := CheckStatement(text)
		require.Equal(t, want, reason, "%q", text)
	}
	for text, want := range map[string]string{
		"INSERT INTO f(f) VALUES ('delete-all')":                            "f",
		"INSERT OR IGNORE INTO main.\"F\"(rowid, [f]) VALUES (1, 'delete')": "F",
		"INSERT INTO f AS g('f') VALUES ('delete-all')":                     "f",
		"INSERT INTO f(a, b) VALUES ('f', 'f')":                             "",
	} {
		require.Equal(t, want, CommandTarget(text), text)
	}
	for _, text := range []string{"REPLACE INTO a VALUES (1)", "CREATE TRIGGER x AFTER UPDATE ON a BEGIN replace/**/into b VALUES (1); END",
		"UPDATE OR REPLACE a SET b = 1", "INSERT OR REPLACE INTO a VALUES (1)", "CREATE TABLE a (b UNIQUE ON CONFLICT REPLACE)"} {
		require.True(t, Replaces(Words(text)), text)
	}
	require.False(t, Replaces(Words("UPDATE a SET b = replace(b, 'x', 'y') WHERE c = 'REPLACE INTO'")))
	require.NotPanics(t, func() { Words("/*/") })
	require.Equal(t, []string{"UPDATE"}, Words("/* a */UPDATE/*/"))
	require.Error(t, CheckSteps([]Step{{Step: StepTable, Path: "a.db", Statements: []string{"CREATE TABLE c (a\u00a0b)"}}}))
}
