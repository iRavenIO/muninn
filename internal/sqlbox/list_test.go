package sqlbox

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The list in the README of this package, all of it, by its rows: what is never allowed answers not_allowed as a query,
// as a change and in a template, in whatever words SQLite says its own no.
func TestAuthorizer_TheWholeList(t *testing.T) {
	never := map[string][]string{
		"other files and transactions": {"ATTACH 'x' AS y", "ATTACH DATABASE ':memory:' AS y", "DETACH y", "DETACH DATABASE main",
			"BEGIN", "BEGIN EXCLUSIVE", "COMMIT", "END", "ROLLBACK", "ROLLBACK TO a", "SAVEPOINT a", "RELEASE a", "VACUUM", "VACUUM main",
			"VACUUM INTO 'x'", "EXPLAIN ATTACH 'x' AS y"},
		"temp": {"CREATE TEMP TABLE z(a)", "CREATE TABLE temp.z(a)", "CREATE TEMP TABLE z AS SELECT 1", "CREATE TEMP VIEW z AS SELECT 1",
			"CREATE VIEW temp.z AS SELECT 1", "CREATE TEMP TRIGGER z AFTER INSERT ON t BEGIN SELECT 1; END",
			"CREATE TRIGGER temp.z AFTER INSERT ON t BEGIN SELECT 1; END", "CREATE VIRTUAL TABLE temp.z USING fts5(a)",
			"CREATE INDEX temp.z ON t(a)", "SELECT * FROM temp.sqlite_schema", "SELECT * FROM temp.z", "SELECT * FROM sqlite_temp_schema",
			"SELECT * FROM sqlite_temp_master", "INSERT INTO temp.z VALUES (1)", "UPDATE temp.z SET a = 1", "DELETE FROM temp.z",
			"DROP TABLE temp.z", "CREATE TRIGGER z AFTER INSERT ON temp.t BEGIN SELECT 1; END", "DROP VIEW temp.z", "DROP INDEX temp.z", "DROP TRIGGER temp.z",
			"ALTER TABLE temp.z RENAME TO y", "ALTER TABLE temp.z ADD COLUMN b", "ALTER TABLE \"temp\".z ADD COLUMN b",
			"ALTER TABLE [temp].z DROP COLUMN a", "ALTER TABLE temp.z RENAME a TO b", "ANALYZE temp", "ANALYZE temp.z",
			"PRAGMA temp.table_info(z)", "PRAGMA temp.user_version"},
		"tables of SQLite's own": {"INSERT INTO sqlite_schema(sql) VALUES ('x')", "UPDATE sqlite_schema SET sql = 'x'", "DELETE FROM sqlite_schema",
			"DELETE FROM sqlite_master", "UPDATE main.sqlite_master SET sql = 'x'", "DROP TABLE sqlite_schema", "DROP TABLE sqlite_master",
			"DROP TABLE main.sqlite_schema", "DROP TABLE IF EXISTS \"sqlite_schema\"", "ALTER TABLE sqlite_schema RENAME TO x",
			"ALTER TABLE SQLite_Master RENAME TO x", "ALTER TABLE sqlite_schema RENAME sql TO x", "ALTER TABLE sqlite_schema ADD COLUMN x",
			"ALTER TABLE sqlite_schema DROP COLUMN sql", "ALTER TABLE t RENAME TO sqlite_x", "CREATE TABLE sqlite_x(a)",
			"CREATE TABLE IF NOT EXISTS sqlite_x(a)", "CREATE TABLE SQLITE_X AS SELECT 1", "CREATE TABLE \"sqlite_x\"(a)",
			"CREATE VIEW sqlite_x AS SELECT 1", "CREATE INDEX sqlite_x ON t(a)", "CREATE INDEX x ON sqlite_schema(sql)",
			"CREATE TRIGGER sqlite_x AFTER INSERT ON t BEGIN SELECT 1; END", "CREATE VIRTUAL TABLE sqlite_x USING fts5(a)",
			"CREATE TRIGGER x AFTER INSERT ON sqlite_schema BEGIN SELECT 1; END", "SELECT * FROM sqlite_dbpage", "SELECT * FROM sqlite_stmt",
			"INSERT INTO sqlite_dbpage VALUES (1, 2)", "CREATE TABLE n_data(a)", "DROP TABLE sqlite_nothing"},
		"the tables behind FTS5": {"INSERT INTO n_data VALUES (1, 2)", "UPDATE n_data SET block = 1", "DELETE FROM n_data", "DROP TABLE n_data",
			"DROP TABLE n_content", "ALTER TABLE n_data RENAME TO x", "ALTER TABLE n_data ADD COLUMN x", "ALTER TABLE n_data DROP COLUMN block",
			"ALTER TABLE n_data RENAME block TO x", "CREATE INDEX x ON n_data(block)", "CREATE TRIGGER x AFTER INSERT ON n_data BEGIN SELECT 1; END"},
		"other modules": {"CREATE VIRTUAL TABLE z USING fts3(a)", "CREATE VIRTUAL TABLE z USING fts4(a)", "CREATE VIRTUAL TABLE z USING rtree(a, b, c)",
			"CREATE VIRTUAL TABLE z USING rtree_i32(a, b, c)", "CREATE VIRTUAL TABLE z USING geopoly(a)", "CREATE VIRTUAL TABLE z USING fts5vocab(n, row)",
			"CREATE VIRTUAL TABLE z USING dbstat", "CREATE VIRTUAL TABLE z USING json_each", "CREATE VIRTUAL TABLE z USING generate_series",
			"CREATE VIRTUAL TABLE z USING csv(filename = 'x')", "CREATE VIRTUAL TABLE z USING no_such_module(a)",
			"SELECT * FROM generate_series(1, 2)", "SELECT * FROM main.generate_series(1, 2)", "SELECT * FROM dbstat", "SELECT * FROM fts5vocab",
			"SELECT * FROM fts3", "SELECT * FROM fts4", "SELECT * FROM rtree", "SELECT * FROM geopoly", "SELECT * FROM fts3tokenize",
			"SELECT * FROM bytecode('SELECT 1')", "SELECT * FROM tables_used('SELECT 1')"},
		"other pragmas": {"PRAGMA writable_schema = 1", "PRAGMA journal_mode = off", "PRAGMA journal_mode", "PRAGMA cache_size = 1", "PRAGMA mmap_size = 1",
			"PRAGMA trusted_schema = 1", "PRAGMA hard_heap_limit = 0", "PRAGMA foreign_keys = off", "PRAGMA database_list", "PRAGMA page_size = 512",
			"PRAGMA data_version = 5", "PRAGMA integrity_check", "PRAGMA quick_check", "PRAGMA application_id = 7", "PRAGMA optimize",
			"PRAGMA temp_store_directory = 'x'", "PRAGMA function_list", "PRAGMA module_list", "PRAGMA table_xinfo(t)", "PRAGMA index_xinfo(t)",
			"PRAGMA no_such_pragma", "PRAGMA main.no_such_pragma(1)", "EXPLAIN PRAGMA journal_mode", "SELECT * FROM pragma_database_list",
			"SELECT * FROM pragma_function_list", "SELECT * FROM pragma_module_list", "SELECT * FROM pragma_integrity_check",
			"SELECT * FROM pragma_table_xinfo('t')", "SELECT * FROM pragma_no_such_pragma"},
		"functions": {"SELECT unhex('61')", "SELECT unhex('61', ' ')", "SELECT json_patch('{}', '{}')", "SELECT jsonb_patch('{}', '{}')",
			"SELECT snippet(n, 0, 'a', 'b', 'c', 5) FROM n WHERE n MATCH 'x'", "SELECT highlight(n, 0, 'a', 'b') FROM n WHERE n MATCH 'x'",
			"SELECT 'a' REGEXP 'a'", "SELECT regexp('a', 'a')", "SELECT regexp_like('a', 'a')", "SELECT regexp_replace('a', 'a', 'a')",
			"SELECT decimal('1')", "SELECT decimal_mul(1, 1)", "SELECT ieee754(1.0)", "SELECT ieee754_mantissa(1.0)", "SELECT uuid()", "SELECT uuid_str('a')",
			"SELECT base64('a')", "SELECT base85('a')", "SELECT load_extension('x')", "SELECT load_extension('x', 'y')", "SELECT readfile('x')",
			"SELECT writefile('x', 'a')", "SELECT edit('a')", "SELECT fts3_tokenizer('simple')", "SELECT sqlite_log(1, 'a')", "SELECT sqlite_version()",
			"SELECT sqlite_source_id()", "SELECT sqlite_compileoption_get(1)", "SELECT sqlite_compileoption_used('x')", "SELECT sqlite_offset(a) FROM t",
			"SELECT sqlite_rename_quotefix('main', 'a')", "SELECT sqlite_no_such()"},
		"inside something else": {"EXPLAIN SELECT load_extension('x')", "EXPLAIN QUERY PLAN SELECT * FROM dbstat", "WITH z AS (SELECT readfile('x')) SELECT * FROM z",
			"SELECT (SELECT count(*) FROM pragma_database_list)", "SELECT a FROM t WHERE a = sqlite_version()", "SELECT a FROM t ORDER BY base64(a)"},
	}
	// What a change may do is refused to a query, as the first row says.
	onlyChange := []string{"INSERT INTO t VALUES (1, 2, 3)", "REPLACE INTO t VALUES (1, 2, 3)", "UPDATE t SET a = 1", "DELETE FROM t", "DELETE FROM t RETURNING a",
		"CREATE TABLE z(a)", "CREATE TABLE z AS SELECT 1", "CREATE INDEX z ON t(a)", "CREATE VIEW z AS SELECT 1",
		"CREATE TRIGGER z AFTER INSERT ON t BEGIN SELECT 1; END", "DROP TABLE t", "DROP INDEX i", "DROP VIEW v", "DROP TRIGGER g",
		"ALTER TABLE t ADD COLUMN z", "ALTER TABLE t DROP COLUMN c", "ALTER TABLE t RENAME TO z", "ALTER TABLE t RENAME c TO z", "REINDEX", "REINDEX i",
		"ANALYZE", "ANALYZE t", "PRAGMA user_version = 4", "CREATE VIRTUAL TABLE z USING fts5(a)", "DROP TABLE n", "INSERT INTO n VALUES ('x')"}
	// What is merely wrong stays that, though it stands close to the list.
	wrong := []string{"ALTER TABLE no_such_table RENAME TO x", "DROP TABLE no_such_table", "SELECT * FROM no_such_table", "DROP INDEX no_such_index",
		"DROP TRIGGER no_such_trigger", "DROP VIEW no_such_view", "SELECT 'sqlite_x' FROM no_such_table", "SELECT no_such_column FROM t",
		"CREATE TABLE t(a)", "ALTER TABLE t RENAME TO u", "ALTER TABLE t RENAME no_such TO sqlite_x", "CREATE TABLE x(a, a)",
		"SELECT * FROM \"object name reserved for internal use: x\"", "SELECT * FROM \"table x may not be dropped\"", "SELECT * FROM temporary.z",
		"ALTER TABLE t RENAME c TO \"a\"", "DROP TABLE v", "DROP VIEW t", "SELECT * FROM sqlitex", "SELECT * FROM \"unknown database temp\"",
		"INSERT INTO t(\"x may not be altered\") VALUES (1)", "INSERT INTO t(\"x may not be modified\") VALUES (1)", "DROP INDEX temporary",
		"DROP INDEX sqlite_autoindex_u_1", "ALTER TABLE v RENAME TO x", "ALTER TABLE v ADD COLUMN x", "DROP TRIGGER \"no such trigger: temp.z\"",
		"SELECT * FROM \"object name reserved for internal use: \"", "SELECT \"cannot create trigger on system table\" FROM no_such_table",
		// SQLite names nothing in its answer to this one.
		"REINDEX no_such", "REINDEX temp.z"}
	schema := []string{"CREATE TABLE t(a, b, c)", "CREATE TABLE u(a UNIQUE)", "CREATE VIRTUAL TABLE n USING fts5(x)", "CREATE INDEX i ON t(a)",
		"CREATE VIEW v AS SELECT a FROM t", "CREATE TRIGGER g AFTER INSERT ON u BEGIN SELECT 1; END"}
	template := func(sql string) error {
		ctx, stop := Within(context.Background(), time.Minute)
		defer stop()
		d, err := OpenMaking(ctx, made(t, schema...), 64*megabyte)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		_, err = d.Exec(ctx, []Stmt{{SQL: sql}})
		return err
	}
	f := made(t, schema...)
	for row, list := range never {
		t.Run(strings.ReplaceAll(row, " ", "_"), func(t *testing.T) {
			for _, sql := range list {
				if _, err := ask(t, f, sql); reason(err) != NotAllowed {
					t.Errorf("%s as a query: %s", sql, reason(err))
				}
				if _, err := change(t, made(t, schema...), 64*megabyte, sql); reason(err) != NotAllowed {
					t.Errorf("%s as a change: %s", sql, reason(err))
				}
				if err := template(sql); reason(err) != NotAllowed {
					t.Errorf("%s in a template: %s", sql, reason(err))
				}
			}
		})
	}
	t.Run("only_a_change", func(t *testing.T) {
		for _, sql := range onlyChange {
			if _, err := ask(t, f, sql); reason(err) != NotAllowed {
				t.Errorf("%s as a query: %s", sql, reason(err))
			}
			if _, err := change(t, made(t, schema...), 64*megabyte, sql); err != nil {
				t.Errorf("%s as a change: %s", sql, reason(err))
			}
		}
	})
	t.Run("wrong", func(t *testing.T) {
		for _, sql := range wrong {
			if _, err := change(t, made(t, schema...), 64*megabyte, sql); reason(err) != Wrong {
				t.Errorf("%s as a change: %s", sql, reason(err))
			}
		}
	})
}
