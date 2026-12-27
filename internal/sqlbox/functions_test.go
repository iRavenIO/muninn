package sqlbox

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

// The functions answer as those of SQLite do: both are asked the same.
func TestFunctions_AnswerLikeSQLite(t *testing.T) {
	open := func(ours bool) *sqlite3.Conn {
		c, err := sqlite3.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if ours {
			c.SetInterrupt(context.Background())
			if err := replaceFunctions(c, maxValue); err != nil {
				t.Fatal(err)
			}
		}
		return c
	}
	a, b := open(false), open(true)
	r := rand.New(rand.NewPCG(3, 4))
	value := func(from []string) string {
		if r.IntN(25) == 0 {
			return []string{"NULL", "12", "1.5", "x'6162'", "x''", "x'ff61'"}[r.IntN(6)]
		}
		var s strings.Builder
		for range r.IntN(7) {
			s.WriteString(from[r.IntN(len(from))])
		}
		return "'" + s.String() + "'"
	}
	letters := []string{"a", "b", "A", "é", "É", "日", " ", "😀"}
	signs := append([]string{"%", "_", "*", "?", "[", "]", "^", "-", "%", "*", "\\", "[a-b]", "[^a]"}, letters...)
	get := func(c *sqlite3.Conn, sql string) string {
		q, _, err := c.Prepare("SELECT quote(" + sql + "), typeof(" + sql + ")")
		if err != nil {
			return "error"
		}
		defer func() { _ = q.Close() }()
		if !q.Step() {
			return "error"
		}
		return q.ColumnText(0) + " " + q.ColumnText(1)
	}
	for range 3000 {
		v := func() string { return value(letters) }
		p := func() string { return value(signs) }
		for _, sql := range []string{
			fmt.Sprintf("instr(%s, %s)", v(), v()), fmt.Sprintf("replace(%s, %s, %s)", v(), v(), v()),
			fmt.Sprintf("trim(%s)", v()), fmt.Sprintf("trim(%s, %s)", v(), v()),
			fmt.Sprintf("ltrim(%s, %s)", v(), v()), fmt.Sprintf("rtrim(%s, %s)", v(), v()),
			fmt.Sprintf("like(%s, %s)", p(), v()), fmt.Sprintf("like(%s, %s, '\\')", p(), v()),
			fmt.Sprintf("like(%s, %s, '%%')", p(), v()), fmt.Sprintf("glob(%s, %s)", p(), v()),
		} {
			if x, y := get(a, sql), get(b, sql); x != y {
				t.Fatalf("%s: SQLite says %s, we say %s", sql, x, y)
			}
		}
	}
}

// 8 MB looked for in 4 MB and its like. In SQLite one call runs for seconds and more; here the clock ends it.
func TestFunctions_EndWithTheTime(t *testing.T) {
	const big = 8 * megabyte
	a := func(n int) string { return strings.Repeat("a", n) }
	for name, c := range map[string]struct {
		sql    string
		params []any
	}{
		"instr":   {"SELECT instr(?, ?)", []any{a(big), a(big/2) + "b"}},
		"replace": {"SELECT replace(?, ?, 'x')", []any{a(big), a(big/2) + "b"}},
		"trim":    {"SELECT trim(?, ?)", []any{strings.Repeat("\u0101", big/2), strings.Repeat("é", big/4) + "\u0101"}},
		"ltrim":   {"SELECT ltrim(?, ?)", []any{strings.Repeat("\u0101", big/2), strings.Repeat("é", big/4) + "\u0101"}},
		"rtrim":   {"SELECT rtrim(?, ?)", []any{strings.Repeat("\u0101", big/2), strings.Repeat("é", big/4) + "\u0101"}},
		"like":    {"SELECT ? LIKE ?", []any{a(big), "%" + a(big/2) + "b"}},
		"glob":    {"SELECT ? GLOB ?", []any{a(big), "*" + a(big/2) + "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := made(t, "CREATE TABLE t(a)")
			// Again and again, so that also what is quick for one call lasts longer than the time.
			first := "(? || i)"
			if name == "rtrim" {
				first = "(i || ?)" // what stands at the end is what it looks at
			}
			sql := "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000000) SELECT count(*) FROM n WHERE (" +
				strings.Replace(strings.TrimPrefix(c.sql, "SELECT "), "?", first, 1) + ") = i"
			ctx, stop := Within(context.Background(), 300*time.Millisecond)
			defer stop()
			d, err := open(ctx, f, false, bounds{heap: 8 * big, value: 2 * big})
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			d.conn.Limit(sqlite3.LIMIT_LIKE_PATTERN_LENGTH, 2*big)
			_, err = d.Query(ctx, Stmt{sql, c.params})
			end, _ := ctx.Deadline()
			if reason(err) != "sql_timeout" {
				t.Fatalf("%v %s", err, reason(err))
			}
			// As with the shapes no time is a failure. With the functions of SQLite this does not end within the hour.
			t.Logf("%s after the deadline", time.Since(end))
		})
	}
}

// The clock is looked at after a counted amount of work, however slow the machine is.
func TestFunctions_CountTheirWork(t *testing.T) {
	ended, stop := context.WithCancel(context.Background())
	stop()
	s, p := bytes.Repeat([]byte("a"), 4*megabyte), append(bytes.Repeat([]byte("a"), 2*megabyte), 'b')
	fresh := func() *watch { return &watch{ended, between} }
	if _, ok := index(fresh(), s, p); ok {
		t.Error("instr went on")
	}
	if _, state := replaced(fresh(), s, p, nil, 10*megabyte); state != timeOver {
		t.Error("replace went on")
	}
	if _, ok := charsOf(fresh(), s); ok {
		t.Error("trim went on through the characters")
	}
	if _, ok := trimmed(fresh(), s, &chars{low: [4]uint64{0, 1 << ('a' - 64)}}, true, false); ok {
		t.Error("ltrim went on")
	}
	if _, ok := matches(fresh(), append([]byte("%"), p...), s, likeRules); ok {
		t.Error("like went on")
	}
	if _, ok := matches(fresh(), append([]byte("*["), s...), s, globRules); ok {
		t.Error("glob went on")
	}
	at, ok := index(&watch{context.Background(), between}, append(bytes.Repeat([]byte("ab"), megabyte), p...), []byte("aaa"))
	if !ok || at != 2*megabyte {
		t.Errorf("instr: %d %v", at, ok)
	}
}
