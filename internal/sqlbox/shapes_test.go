//go:build !race

// One goroutine runs each of these, so the race detector finds nothing here, and it makes SQLite many times slower.

package sqlbox

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// shapes are statements that are made to be long, deep or wide. Every one has to end soon after its time, or be
// refused, and none may end the process.
var shapes = map[string]string{
	"like of SQLite":     "SELECT count(*) FROM big AS a, big AS b, big AS c WHERE a.v LIKE '%' || substr(b.v, 1, 40000) || 'b'",
	"printf wide":        "SELECT length(printf('%*c', 1000000000, 'x'))",
	"printf repeated":    "SELECT sum(length(printf('%.*c', 900000 + i, 'x'))) FROM many",
	"printf float":       "SELECT sum(length(printf('%.900000f', i))) FROM many",
	"zeroblob":           "SELECT zeroblob(2000000000)",
	"randomblob":         "SELECT randomblob(2000000000)",
	"randomblob again":   "SELECT sum(length(randomblob(1000000))) FROM many",
	"group_concat":       "SELECT length(group_concat(v)) FROM big, many",
	"group_concat over":  "SELECT sum(length(x)) FROM (SELECT group_concat(i) OVER (ORDER BY i ROWS BETWEEN 100000 PRECEDING AND CURRENT ROW) AS x FROM many)",
	"json group":         "SELECT length(json_group_array(v)) FROM big, many",
	"json group over":    "SELECT sum(length(x)) FROM (SELECT json_group_array(i) OVER (ORDER BY i ROWS BETWEEN 50000 PRECEDING AND CURRENT ROW) AS x FROM many)",
	"json extract":       "SELECT count(json_extract(j, '$[' || i || ']')) FROM js, many",
	"json label":         "SELECT count(json_extract(jo, '$.k' || i)) FROM js, many",
	"json many paths":    "SELECT json_set(j, " + strings.TrimSuffix(strings.Repeat("'$[#]', 1, ", 31), ", ") + ") FROM js, many",
	"json remove":        "SELECT sum(length(json_remove(j, '$[1]', '$[1]', '$[1]', '$[1]', '$[1]'))) FROM js, many",
	"json pretty":        "SELECT sum(length(json_pretty(j))) FROM js, many",
	"json deep":          "SELECT json(printf('%.*c', 500000, '['))",
	"json each":          "SELECT count(*) FROM js, json_each(js.j) AS a, json_tree(js.j) AS b",
	"json deep pretty":   "SELECT length(json_pretty(replace(printf('%.*c', 900, 'x'), 'x', '[') || replace(printf('%.*c', 900, 'x'), 'x', ']')))",
	"recursive":          "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n",
	"recursive distinct": "WITH RECURSIVE n(i) AS (SELECT 1 UNION SELECT i + 1 FROM n) SELECT count(*) FROM n",
	"sort":               "SELECT v FROM (SELECT hex(randomblob(20000)) AS v FROM many) ORDER BY v",
	"join":               "SELECT count(*) FROM many a, many b, many c WHERE a.i + b.i = c.i * 2",
	"hex":                "SELECT sum(length(hex(randomblob(400000)))) FROM many",
	"quote":              "SELECT sum(length(quote(randomblob(400000)))) FROM many",
	"unistr":             "SELECT sum(length(unistr_quote(v))) FROM big, many",
	"concat":             "SELECT sum(length(concat_ws(v, 1, 2, 3, 4, 5, 6, 7, 8))) FROM big, many",
	"concat again":       "SELECT v || v || v || v || v || v || v || v || v || v || v || v || v FROM big",
	"upper":              "SELECT sum(length(upper(lower(v)))) FROM big, many",
	"soundex":            "SELECT count(soundex(printf('%.*c', 900000 + i, '1'))) FROM many",
	"strftime":           "SELECT sum(length(strftime(replace(printf('%.*c', 80000, 'x'), 'x', '%s'), i))) FROM many",
	"compound":           strings.TrimSuffix(strings.Repeat("SELECT 1 UNION ALL ", 5000), " UNION ALL "),
	"nested brackets":    "SELECT " + strings.Repeat("(", 40000) + "1" + strings.Repeat(")", 40000),
	"nested selects":     strings.Repeat("SELECT * FROM (", 5000) + "SELECT 1" + strings.Repeat(")", 5000),
	"nested expressions": "SELECT " + strings.Repeat("abs(", 15000) + "1" + strings.Repeat(")", 15000),
	"many joins":         "SELECT count(*) FROM few a" + strings.Repeat(" JOIN few", 60),
	"many terms":         "SELECT count(*) FROM few WHERE " + strings.Repeat("i = 1 OR ", 9000) + "i = 2",
	"many in":            "SELECT count(*) FROM few WHERE i IN (" + strings.Repeat("1,", 45000) + "2)",
	"views in views":     "SELECT count(*) FROM w12",
	"fts prefix":         "SELECT count(*) FROM n WHERE n MATCH 'a* OR b* OR c* OR d*'",
	"fts long":           "SELECT count(*) FROM n WHERE n MATCH '" + strings.Repeat("a OR ", 15000) + "b'",
	"fts brackets":       "SELECT count(*) FROM n WHERE n MATCH '" + strings.Repeat("(", 40000) + "a" + strings.Repeat(")", 40000) + "'",
	"fts long and":       "SELECT count(*) FROM n WHERE n MATCH replace(printf('%.*c', 500000, 'x'), 'x', 'a ')",
	"fts long less":      "SELECT count(*) FROM n WHERE n MATCH replace(printf('%.*c', 60000, 'x'), 'x', 'a* ')",
	"fts long or less":   "SELECT count(*) FROM n WHERE n MATCH replace(printf('%.*c', 60000, 'x'), 'x', 'a OR ') || 'b'",
	"fts long or":        "SELECT count(*) FROM n WHERE n MATCH replace(printf('%.*c', 200000, 'x'), 'x', 'a OR ') || 'b'",
	"fts long phrase":    "SELECT count(*) FROM n WHERE n MATCH '\"' || replace(printf('%.*c', 400000, 'x'), 'x', 'a ') || '\"'",
	"fts long prefixes":  "SELECT count(*) FROM n WHERE n MATCH replace(printf('%.*c', 150000, 'x'), 'x', 'a* OR ') || 'b'",
	"fts long near":      "SELECT count(*) FROM n WHERE n MATCH 'NEAR(' || replace(printf('%.*c', 400000, 'x'), 'x', 'a ') || ', 1000000)'",
	"fts long not":       "SELECT count(*) FROM n WHERE n MATCH replace(printf('%.*c', 150000, 'x'), 'x', 'a NOT ') || 'b'",
	"fts rank":           "SELECT count(*) FROM n, many WHERE n MATCH 'a OR b OR c OR d' AND rank MATCH 'bm25(1.0)' ORDER BY rank",
	"fts near":           "SELECT count(*) FROM n, many WHERE n MATCH 'NEAR(a a a a a a a a, 1000000)'",
	"fts bm25":           "SELECT * FROM (SELECT bm25(n) AS b FROM n, many WHERE n MATCH 'a OR b OR c') WHERE b > 5",
}

func init() {
	// SQLite looks at the time once in a thousand steps. These put as much work as can be into those.
	for name, call := range map[string]string{
		"json_pretty": "json_pretty(j)", "json": "json(j)", "json_valid": "json_valid(j)", "jsonb": "jsonb(j)", "quote": "quote(m)", "upper": "upper(m)", "hex": "hex(substr(m, 1, 499999))",
		"char": "char(length(m))", "unistr": "unistr(m)", "unistr_quote": "unistr_quote(m)", "strftime": "strftime(p, 0)",
		"printf": "printf('%q', m)", "printf float": "printf('%.900000f', i)", "soundex": "soundex(m)", "length": "length(m)", "substr": "substr(m, 900000, 1)",
		"randomblob": "randomblob(900000)", "json_set": "json_set(j, '$[1]', 1)", "json_group": "json_quote(m)", "unicode": "m < m || 'a'",
		"json_each": "(SELECT count(*) FROM json_each(j))", "add": "m || i", "json_error_position": "json_error_position(j)",
		"instr": "instr(m, 'b')", "like": "m LIKE '%b'", "trim": "trim(m, 'a')", "replace": "replace(m, 'aa', 'b')",
	} {
		column := "length(" + call + ") + length(" + call + ") + length(" + call + ")"
		shapes["wide "+name] = "SELECT " + column + strings.Repeat(", "+column, 98) + " FROM wide, many"
	}
}

var writeShapes = map[string]string{
	"trigger that calls itself": "INSERT INTO loop VALUES (1)",
	"trigger that grows":        "INSERT INTO grow VALUES (1)",
	"triggers in a row":         "INSERT INTO c0 VALUES (1)",
	"fts insert":                "INSERT INTO n SELECT replace(printf('%.*c', 400000, 'x'), 'x', 'a ') FROM many",
	"fts optimize":              "INSERT INTO n(n) VALUES ('optimize')",
	"fts rebuild":               "INSERT INTO n(n) VALUES ('rebuild')",
	"fts check":                 "INSERT INTO n(n) VALUES ('integrity-check')",
	"fts drop":                  "DROP TABLE n",
	"fts delete":                "DELETE FROM n",
	"update all":                "UPDATE many SET i = i + (SELECT count(*) FROM many)",
	"index of functions":        "CREATE INDEX slow ON many((length(printf('%.*c', 1000000, 'x')) + i))",
	"insert without end":        "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) INSERT INTO grow SELECT i FROM n",
}

func shaped(t testing.TB) *File {
	list := []string{
		"CREATE TABLE many(i)", "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100000) INSERT INTO many SELECT i FROM n",
		"CREATE TABLE few(i)", "INSERT INTO few VALUES (1)",
		"CREATE TABLE big(v)", "INSERT INTO big SELECT printf('%.*c', 200000, 'a') FROM many LIMIT 10",
		"CREATE TABLE js(j, jo)", "INSERT INTO js SELECT json_group_array(i), json_group_object('k' || i, i) FROM (SELECT i FROM many LIMIT 40000)",
		"CREATE VIRTUAL TABLE n USING fts5(x)", "INSERT INTO n SELECT replace(printf('%.*c', 100000, 'x'), 'x', 'a b c d ') FROM many LIMIT 10",
		"CREATE TABLE wide(m, j, p)", "INSERT INTO wide SELECT printf('%.*c', 400000, 'a'), (SELECT j FROM js), replace(printf('%.*c', 100000, 'x'), 'x', '%s')",
		"CREATE TABLE loop(i)", "CREATE TRIGGER l AFTER INSERT ON loop BEGIN INSERT INTO loop VALUES (new.i + 1); INSERT INTO loop VALUES (new.i + 1); END",
		"CREATE TABLE grow(i)", "CREATE TRIGGER g AFTER INSERT ON grow BEGIN INSERT INTO grow SELECT i + 1 FROM grow; END",
		"CREATE VIEW w0 AS SELECT i FROM many",
	}
	for i := range 12 {
		a, b := string(rune('0'+i%10)), string(rune('0'+(i+1)%10))
		if i >= 10 {
			a = "1" + a
		}
		if i+1 >= 10 {
			b = "1" + b
		}
		list = append(list, "CREATE VIEW w"+b+" AS SELECT x.i FROM w"+a+" x, w"+a+" y WHERE x.i = y.i")
	}
	for i := range 30 {
		a, b := "c"+strconv.Itoa(i), "c"+strconv.Itoa(i+1)
		list = append(list, "CREATE TABLE "+a+"(i)", "CREATE TRIGGER g"+a+" AFTER INSERT ON "+a+" BEGIN INSERT INTO "+b+" VALUES (1), (2); END")
	}
	return made(t, append(list, "CREATE TABLE c30(i)")...)
}

func TestShapes_EndOrAreRefused(t *testing.T) {
	const given = 300 * time.Millisecond
	f := shaped(t)
	for name, sql := range shapes {
		t.Run(name, func(t *testing.T) {
			onTime(t, given, func() error {
				_, err := askIn(t, f, given, sql)
				return err
			})
		})
	}
	for name, sql := range writeShapes {
		t.Run(name, func(t *testing.T) {
			onTime(t, given, func() error {
				// Its own file each time, made outside the time.
				g := copyOf(t, f)
				ctx, stop := Within(t.Context(), given)
				defer stop()
				d, err := OpenWrite(ctx, g, 64*megabyte)
				if err != nil {
					return err
				}
				defer d.Close()
				_, err = d.Exec(ctx, []Stmt{{SQL: sql}})
				return err
			})
		})
	}
}
