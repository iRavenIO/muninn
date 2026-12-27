package sqlbox

import (
	"errors"
	"strings"
	"sync"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

// guard says what a statement may do. What it does not name is refused.
type guard struct {
	write bool
	// own is set while the package runs a statement of its own that a caller may not.
	own bool
	// making is that the same statements are run again on other files and have to do the same there.
	making bool
	// adding is that nothing may be taken away: no row is deleted and nothing is dropped.
	adding bool
	// last is that a row got the highest number there is: SQLite takes the next one by chance.
	last bool
	// altering is set from an ALTER TABLE on to the next statement: SQLite then looks through the schema of temp, which
	// is empty, in statements of its own.
	altering bool
	// refused is that it refused something since it was last cleared.
	refused bool
	// shadows are, while adding, the tables that full text indexes keep for themselves, in small letters.
	shadows map[string]bool
	// deleting is that what was refused is a row that a trigger of the file would delete.
	deleting bool
}

func set(words string) map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(words) {
		m[w] = true
	}
	return m
}

// functions are the built-in functions that a statement may call. Not among them, and why, is in the
// README of this package.
var functions = set(`
	-> ->> abs acos acosh asin asinh atan atan2 atanh avg bm25 ceil ceiling changes char coalesce concat concat_ws cos
	cosh count cume_dist current_date current_time current_timestamp date datetime degrees dense_rank exp first_value
	floor format glob group_concat hex if ifnull iif instr json json_array json_array_insert
	json_array_length json_error_position json_extract json_group_array json_group_object json_insert json_object
	json_pretty json_quote json_remove json_replace json_set json_type json_valid jsonb jsonb_array
	jsonb_array_insert jsonb_extract jsonb_group_array jsonb_group_object jsonb_insert jsonb_object jsonb_remove
	jsonb_replace jsonb_set julianday lag last_insert_rowid last_value lead length like likelihood likely ln log log10
	log2 lower ltrim match max min mod nth_value ntile nullif octet_length percent_rank pi pow power printf quote
	radians random randomblob rank replace round row_number rtrim sign sin sinh soundex sqrt strftime string_agg
	substr substring subtype sum tan tanh time timediff total total_changes trim trunc typeof unicode unistr
	unistr_quote unixepoch unlikely upper zeroblob`)

// changing are those of them that need not answer the same a second time: the clock, chance, and what the connection
// did before. SQLite calls CURRENT_TIME and its like functions too.
var changing = set(`changes current_date current_time current_timestamp date datetime julianday last_insert_rowid random
	randomblob strftime time timediff total_changes unixepoch`)

// inner are functions that SQLite calls in the statements it writes itself for ALTER TABLE. It refuses them to
// everybody else.
var inner = set(`sqlite_rename_column sqlite_rename_table sqlite_rename_test sqlite_rename_quotefix
	sqlite_drop_column sqlite_drop_constraint sqlite_add_constraint sqlite_find_constraint sqlite_fail`)

// unnamed is what SQLite and the binding have and no statement may use: functions with their counts of arguments, and
// modules, which make virtual tables. changing holds the counts of the functions of that name.
type unnamed struct {
	functions map[string][]int
	changing  map[string][]int
	modules   map[string]bool
}

// has asks for them once, and again only as long as it fails.
var has struct {
	sync.Mutex
	*unnamed
}

func unnamedOnes() (*unnamed, error) {
	has.Lock()
	defer has.Unlock()
	if has.unnamed == nil {
		out, err := askUnnamed()
		if err != nil {
			return nil, err
		}
		has.unnamed = out
	}
	return has.unnamed, nil
}

func askUnnamed() (*unnamed, error) {
	c, err := sqlite3.Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	if err := fts5.Register(c); err != nil {
		return nil, err
	}
	q, _, err := c.Prepare(`SELECT lower(name), narg FROM pragma_function_list UNION SELECT lower(name), NULL FROM pragma_module_list`)
	if err != nil {
		return nil, err
	}
	out := &unnamed{map[string][]int{}, map[string][]int{}, map[string]bool{}}
	for q.Step() {
		name := q.ColumnText(0)
		switch {
		case q.ColumnType(1) != sqlite3.NULL:
			if changing[name] {
				out.changing[name] = append(out.changing[name], q.ColumnInt(1))
			}
			if !functions[name] && !inner[name] {
				out.functions[name] = append(out.functions[name], q.ColumnInt(1))
			}
		case !mayRead[name] && !strings.HasPrefix(name, "pragma_"):
			out.modules[name] = true
		}
	}
	if err := errors.Join(q.Err(), q.Close()); err != nil {
		return nil, err
	}
	if len(out.functions) == 0 || len(out.changing) != len(changing) {
		return nil, errors.New("sqlbox: the functions cannot be told")
	}
	return out, nil
}

// mayRead are the modules that a statement may use.
var mayRead = set("json_each json_tree fts5")

// removeUnnamed takes the modules away and puts a no in the place of each function. The authorizer is asked when a
// statement names one, but not about those that a file from outside names in a virtual table, a generated column, a
// check or an index.
func removeUnnamed(c *sqlite3.Conn) error {
	no, err := unnamedOnes()
	if err != nil {
		return err
	}
	for name := range no.modules {
		if err := c.CreateModule[sqlite3.VTab](name, nil, nil); err != nil {
			return err
		}
	}
	for name, counts := range no.functions {
		for _, n := range counts {
			if err := c.CreateFunction(name, n, pure, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
				ctx.ResultError(sqlite3.AUTH)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// forget makes the connection know neither the functions that no statement may use nor, for a making, those that
// change. An expression that calls one can then not be prepared, wherever it stands: the authorizer is not asked about
// a generated column that ALTER TABLE added.
func forget(c *sqlite3.Conn, making bool) error {
	no, err := unnamedOnes()
	if err != nil {
		return err
	}
	all := []map[string][]int{no.functions}
	if making {
		all = append(all, no.changing)
	}
	for _, m := range all {
		for name, counts := range m {
			for _, n := range counts {
				if err := c.CreateFunction(name, n, 0, nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// pragmas may be read. FTS5 reads data_version itself, a counter.
var pragmas = set("table_info table_list index_list index_info foreign_key_list user_version data_version")

func (g *guard) decide(op sqlite3.AuthorizerActionCode, a, b, schema, inner string) sqlite3.AuthorizerReturnCode {
	// CREATE TABLE temp.t is told as a table like any other, but for the schema it goes to.
	if op == sqlite3.AUTH_ALTER_TABLE {
		g.altering = true
	}
	if (!strings.EqualFold(schema, "temp") || g.altering) && g.allows(op, strings.ToLower(a), strings.ToLower(b)) {
		return sqlite3.AUTH_OK
	}
	g.refused = true
	g.deleting = g.deleting || g.adding && op == sqlite3.AUTH_DELETE && inner != ""
	return sqlite3.AUTH_DENY
}

func (g *guard) allows(op sqlite3.AuthorizerActionCode, a, b string) bool {
	switch op {
	case sqlite3.AUTH_SELECT, sqlite3.AUTH_RECURSIVE:
		return true
	case sqlite3.AUTH_READ:
		pragma, is := strings.CutPrefix(a, "pragma_")
		no, err := unnamedOnes()
		return err == nil && !no.modules[a] && (!is || pragmas[pragma])
	case sqlite3.AUTH_FUNCTION:
		if g.making && changing[b] {
			return false
		}
		return functions[b] || g.write && inner[b] || distances[b] != nil
	case sqlite3.AUTH_PRAGMA:
		switch a {
		case "user_version":
			return b == "" || g.write
		case "data_version":
			return b == ""
		case "secure_delete":
			return g.own
		}
		return pragmas[a]
	case sqlite3.AUTH_TRANSACTION:
		return g.own
	}
	if !g.write {
		return false
	}
	if g.adding {
		switch op {
		case sqlite3.AUTH_DELETE:
			// What a full text index rewrites of its own.
			return g.shadows[a]
		case sqlite3.AUTH_DROP_TABLE, sqlite3.AUTH_DROP_INDEX, sqlite3.AUTH_DROP_VIEW, sqlite3.AUTH_DROP_TRIGGER,
			sqlite3.AUTH_DROP_VTABLE, sqlite3.AUTH_CREATE_TRIGGER:
			return false
		}
	}
	switch op {
	case sqlite3.AUTH_INSERT, sqlite3.AUTH_UPDATE, sqlite3.AUTH_DELETE,
		sqlite3.AUTH_CREATE_TABLE, sqlite3.AUTH_CREATE_INDEX, sqlite3.AUTH_CREATE_VIEW, sqlite3.AUTH_CREATE_TRIGGER,
		sqlite3.AUTH_DROP_TABLE, sqlite3.AUTH_DROP_INDEX, sqlite3.AUTH_DROP_VIEW, sqlite3.AUTH_DROP_TRIGGER,
		sqlite3.AUTH_ALTER_TABLE, sqlite3.AUTH_REINDEX, sqlite3.AUTH_ANALYZE:
		return true
	case sqlite3.AUTH_CREATE_VTABLE, sqlite3.AUTH_DROP_VTABLE:
		if b == "fts5" && g.adding {
			for _, own := range []string{"_data", "_idx", "_content", "_docsize", "_config"} {
				g.shadows[a+own] = true // made by this statement, and filled by it
			}
		}
		return b == "fts5"
	}
	return false
}
